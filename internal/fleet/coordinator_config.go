package fleet

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/versality/spore/internal/coordinator/tokenmonitor"
	"github.com/versality/spore/internal/sporetoml"
	"github.com/versality/spore/internal/task"
)

// CoordinatorConfig captures the [coordinator] section from a project's
// spore.toml, with driver and model possibly replaced by the host-side
// override a swap writes. Empty fields fall through to env-var overrides and the
// kernel defaults; nothing in this struct overrides an explicit env.
type CoordinatorConfig struct {
	// Driver is the agent provider ("claude", "codex", or a binary
	// path). When set without an explicit SPORE_COORDINATOR_AGENT it
	// supplies the binary the coordinator session execs and seeds
	// SPORE_COORDINATOR_PROVIDER for launcher scripts that dispatch
	// on provider name.
	Driver string

	// Model is the model identifier passed through to the agent
	// (claude --model <m>, codex -m <m>). Surfaced as
	// SPORE_COORDINATOR_MODEL in the session env.
	Model string

	// Effort is the reasoning effort from [agents.coordinator]
	// (claude --effort <e>, codex model_reasoning_effort). Surfaced as
	// SPORE_COORDINATOR_EFFORT in the session env.
	Effort string

	// Brief is the role-file path. Mirrors SPORE_COORDINATOR_ROLE_FILE;
	// relative paths resolve against projectRoot.
	Brief string

	// ExternalSessionPattern is an RE2 regex matched against tmux
	// session names. When set and a live session matches, EnsureCoordinator
	// treats the coordinator role as externally provided and skips the
	// kernel spawn. Use this when an operator-side process owns the
	// coordinator under a non-spore session name (for example a helm-*
	// session running outside the kernel's spore/<project>/coordinator
	// slot). Empty disables the check and the kernel spawns its own.
	ExternalSessionPattern string

	// TokenCaps holds token_soft, token_wrap and token_force as
	// written; tokenmonitor.ResolveCaps validates and layers them.
	TokenCaps tokenmonitor.CapSettings
}

// LoadCoordinatorConfig reads `[coordinator]` from <projectRoot>/spore.toml,
// then layers the host-side driver override (see DriverOverridePath) on
// top. A missing file returns a zero CoordinatorConfig with no error so
// callers can treat absent config as "use defaults". An unknown key or
// an override error comes back alongside the config built from the
// rest, so one typo does not zero the section. Token caps are checked
// by ResolveTokenCaps: the config is usable with bad ones.
func LoadCoordinatorConfig(projectRoot string) (CoordinatorConfig, error) {
	entries, err := sporetoml.ReadSection(projectRoot, "coordinator")
	if err != nil {
		return CoordinatorConfig{}, fmt.Errorf("coordinator: %w", err)
	}
	cfg, keyErr := coordinatorFromEntries(entries)
	if keyErr != nil {
		keyErr = fmt.Errorf("coordinator: spore.toml %w", keyErr)
	}
	caps := cfg.TokenCaps
	if cfg, err = withAgentsTable(projectRoot, cfg); err != nil {
		// A broken [agents] table must not raise the coordinator's caps.
		return CoordinatorConfig{TokenCaps: caps}, errors.Join(keyErr, err)
	}
	path, err := DriverOverridePath(projectRoot)
	if err != nil {
		return cfg, keyErr
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, keyErr
	}
	if err != nil {
		return cfg, errors.Join(keyErr, fmt.Errorf("coordinator: read %s: %w", path, err))
	}
	ov, err := parseDriverOverride(string(b))
	if err != nil {
		return cfg, errors.Join(keyErr, fmt.Errorf("coordinator: %s: %w", path, err))
	}
	return applyDriverOverride(cfg, ov), keyErr
}

// ResolveTokenCaps is tokenmonitor.ResolveCaps over the config's caps.
// The caps are usable even when it returns an error.
func (c CoordinatorConfig) ResolveTokenCaps() (tokenmonitor.Caps, error) {
	caps, err := tokenmonitor.ResolveCaps(c.TokenCaps)
	if err != nil {
		err = fmt.Errorf("coordinator: %w", err)
	}
	return caps, err
}

// coordinatorWarnOut receives LoadCoordinatorConfigWarn's warnings.
var (
	coordinatorWarnOut io.Writer = os.Stderr
	coordinatorWarned  sync.Map
)

// LoadCoordinatorConfigWarn is LoadCoordinatorConfig for callers that
// carry on with whatever config loaded: the error and any bad token cap
// go to stderr, once per process per message, since one reconcile loads
// the config several times.
func LoadCoordinatorConfigWarn(projectRoot string) CoordinatorConfig {
	cfg, err := LoadCoordinatorConfig(projectRoot)
	_, capErr := cfg.ResolveTokenCaps()
	if err = errors.Join(err, capErr); err != nil {
		msg := strings.ReplaceAll(err.Error(), "\n", "; ")
		if _, dup := coordinatorWarned.LoadOrStore(msg, true); !dup {
			fmt.Fprintf(coordinatorWarnOut, "spore: warning: %s\n", msg)
		}
	}
	return cfg
}

// DriverOverridePath is the host-side file `spore coordinator swap`
// writes: <StateDirForProject>/coordinator/driver.toml. It lives outside
// the project tree so a swap never touches a consumer repo.
func DriverOverridePath(projectRoot string) (string, error) {
	dir, err := task.StateDirForProject(projectRoot)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, CoordinatorSlug, "driver.toml"), nil
}

// parseDriverOverride reads [coordinator] from the override file. Only
// driver and model are allowed: brief and the session pattern stay
// project config.
func parseDriverOverride(content string) (CoordinatorConfig, error) {
	entries, err := sporetoml.ParseSection(content, "coordinator")
	if err != nil {
		return CoordinatorConfig{}, err
	}
	var ov CoordinatorConfig
	for _, e := range entries {
		switch e.Key {
		case "driver":
			ov.Driver = e.Value
		case "model":
			ov.Model = e.Value
		default:
			return CoordinatorConfig{}, fmt.Errorf("line %d: key %q not allowed in the driver override, only driver and model", e.Line, e.Key)
		}
	}
	return ov, nil
}

// withAgentsTable layers [agents.coordinator] over [coordinator]:
// its model wins over [coordinator].model, and it alone sets effort.
func withAgentsTable(projectRoot string, cfg CoordinatorConfig) (CoordinatorConfig, error) {
	agents, err := task.LoadAgentsConfig(projectRoot)
	if err != nil {
		return cfg, fmt.Errorf("coordinator: %w", err)
	}
	s := agents.For(task.AgentRoleCoordinator, "")
	if s.Model != "" {
		cfg.Model = s.Model
	}
	cfg.Effort = s.Effort
	return cfg, nil
}

// applyDriverOverride replaces driver and model together: an override
// driver without a model means the agent's default, as after a swap,
// so a spore.toml model for the other provider must not leak through.
// Effort survives only when the override keeps the configured driver;
// the effort vocabularies differ (codex has no max).
func applyDriverOverride(cfg, ov CoordinatorConfig) CoordinatorConfig {
	if ov.Driver == "" {
		return cfg
	}
	base := cfg.Driver
	if base == "" {
		base = "claude"
	}
	if ov.Driver != base {
		cfg.Effort = ""
	}
	cfg.Driver, cfg.Model = ov.Driver, ov.Model
	return cfg
}

// parseCoordinatorTOML reads only the [coordinator] section. Unknown
// keys are an error so misconfigured spore.toml surfaces loudly.
func parseCoordinatorTOML(content string) (CoordinatorConfig, error) {
	entries, err := sporetoml.ParseSection(content, "coordinator")
	if err != nil {
		return CoordinatorConfig{}, err
	}
	return coordinatorFromEntries(entries)
}

// coordinatorFromEntries builds the config from the known keys and
// reports the unknown ones in one error.
func coordinatorFromEntries(entries []sporetoml.Entry) (CoordinatorConfig, error) {
	var cfg CoordinatorConfig
	var unknown []error
	for _, e := range entries {
		switch e.Key {
		case "driver":
			cfg.Driver = e.Value
		case "model":
			cfg.Model = e.Value
		case "brief":
			cfg.Brief = e.Value
		case "external_session_pattern":
			cfg.ExternalSessionPattern = e.Value
		case "token_soft":
			cfg.TokenCaps.Soft = capSetting(e)
		case "token_wrap":
			cfg.TokenCaps.Wrap = capSetting(e)
		case "token_force":
			cfg.TokenCaps.Force = capSetting(e)
		default:
			unknown = append(unknown, fmt.Errorf("line %d: unknown key %q in [coordinator]", e.Line, e.Key))
		}
	}
	return cfg, errors.Join(unknown...)
}

// capSetting keeps an empty value apart from an absent key, so it is
// reported as bad.
func capSetting(e sporetoml.Entry) string {
	return cmp.Or(e.Value, `""`)
}

// driverPlan is a pending rewrite of the host-side driver override,
// holding the old bytes so a failed swap can undo it. cfg is the
// effective config once the override lands.
type driverPlan struct {
	path         string
	old, content string
	existed      bool
	cfg          CoordinatorConfig
}

// planCoordinatorDriver computes the driver override with driver and
// model set in [coordinator]. An empty model deletes the key. spore.toml
// is read for the effective config but never written; nothing is.
func planCoordinatorDriver(projectRoot, driver, model string) (driverPlan, error) {
	var p driverPlan
	entries, err := sporetoml.ReadSection(projectRoot, "coordinator")
	if err != nil {
		return p, fmt.Errorf("coordinator: %w", err)
	}
	base, err := coordinatorFromEntries(entries)
	if err != nil {
		return p, fmt.Errorf("coordinator: spore.toml: %w", err)
	}
	if base, err = withAgentsTable(projectRoot, base); err != nil {
		return p, err
	}
	if p.path, err = DriverOverridePath(projectRoot); err != nil {
		return p, fmt.Errorf("coordinator: %w", err)
	}
	b, err := os.ReadFile(p.path)
	switch {
	case err == nil:
		p.existed = true
	case !os.IsNotExist(err):
		return p, fmt.Errorf("coordinator: read %s: %w", p.path, err)
	}
	p.old = string(b)
	p.content = sporetoml.SetKey(p.old, "coordinator", "driver", driver)
	if model == "" {
		p.content = sporetoml.DeleteKey(p.content, "coordinator", "model")
	} else {
		p.content = sporetoml.SetKey(p.content, "coordinator", "model", model)
	}
	ov, err := parseDriverOverride(p.content)
	if err != nil {
		return p, fmt.Errorf("coordinator: %s: %w", p.path, err)
	}
	p.cfg = applyDriverOverride(base, ov)
	return p, nil
}

func (p driverPlan) write() error {
	if err := writePrivateFile(p.path, p.content); err != nil {
		return fmt.Errorf("coordinator: write %s: %w", p.path, err)
	}
	return nil
}

func (p driverPlan) rollback() error {
	if !p.existed {
		return os.Remove(p.path)
	}
	return writePrivateFile(p.path, p.old)
}

// writePrivateFile replaces path via a temp file and rename, mode 0600
// in a 0700 directory.
func writePrivateFile(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
