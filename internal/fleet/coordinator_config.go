package fleet

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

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

	// InboxWatchdogEscalateAfter is how many consecutive reconcile
	// ticks may find this coordinator sitting on an un-acknowledged
	// inbox delivery before the watchdog escalates from a silent
	// requeue to a pane nudge. Zero means use
	// DefaultInboxWatchdogEscalateAfter.
	InboxWatchdogEscalateAfter int

	// SoftCap and HardCap are the context-token caps at which the
	// coordinator token monitor asks for a handoff and then a respawn.
	// Zero means use the tokenmonitor defaults; SPORE_COORDINATOR_SOFT_CAP
	// and SPORE_COORDINATOR_HARD_CAP win over both.
	SoftCap int
	HardCap int
}

// LoadInboxWatchdogEscalateAfter reads
// `[coordinator] inbox_watchdog_escalate_after = N` from
// <projectRoot>/spore.toml, falling back to
// DefaultInboxWatchdogEscalateAfter when the key or the file is absent.
func LoadInboxWatchdogEscalateAfter(projectRoot string) (int, error) {
	cfg, err := LoadCoordinatorConfig(projectRoot)
	if err != nil {
		return DefaultInboxWatchdogEscalateAfter, err
	}
	if cfg.InboxWatchdogEscalateAfter < 1 {
		return DefaultInboxWatchdogEscalateAfter, nil
	}
	return cfg.InboxWatchdogEscalateAfter, nil
}

// LoadCoordinatorConfig reads `[coordinator]` from <projectRoot>/spore.toml,
// then layers the host-side driver override (see DriverOverridePath) on
// top. A missing file returns a zero CoordinatorConfig with no error so
// callers can treat absent config as "use defaults". On an override
// error the spore.toml config is still returned alongside it.
func LoadCoordinatorConfig(projectRoot string) (CoordinatorConfig, error) {
	return loadCoordinatorConfig(projectRoot, os.Stderr)
}

// LoadCoordinatorConfigQuiet is LoadCoordinatorConfig without the
// warnings. Stop hooks use it: their stderr becomes the agent's
// feedback on exit 2, and the fleet reconciler already reports the
// same warnings to the journal.
func LoadCoordinatorConfigQuiet(projectRoot string) (CoordinatorConfig, error) {
	return loadCoordinatorConfig(projectRoot, io.Discard)
}

func loadCoordinatorConfig(projectRoot string, warn io.Writer) (CoordinatorConfig, error) {
	entries, err := sporetoml.ReadSection(projectRoot, "coordinator")
	if err != nil {
		return CoordinatorConfig{}, fmt.Errorf("coordinator: %w", err)
	}
	cfg, warnings := coordinatorFromEntries(entries)
	for _, w := range warnings {
		fmt.Fprintf(warn, "coordinator: %s: %s\n", filepath.Join(projectRoot, "spore.toml"), w)
	}
	path, err := DriverOverridePath(projectRoot)
	if err != nil {
		return cfg, nil
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("coordinator: read %s: %w", path, err)
	}
	ov, err := parseDriverOverride(string(b))
	if err != nil {
		return cfg, fmt.Errorf("coordinator: %s: %w", path, err)
	}
	return applyDriverOverride(cfg, ov), nil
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

// applyDriverOverride replaces driver and model together: an override
// driver without a model means the agent's default, as after a swap,
// so a spore.toml model for the other provider must not leak through.
func applyDriverOverride(cfg, ov CoordinatorConfig) CoordinatorConfig {
	if ov.Driver != "" {
		cfg.Driver, cfg.Model = ov.Driver, ov.Model
	}
	return cfg
}

// parseCoordinatorTOML reads only the [coordinator] section. A line
// that is not an entry at all is an error, because the file is then
// not the shape the parser understands.
//
// A key this binary does not know, or a value it cannot use, is a
// warning and nothing more. Hosts run several spore versions at once,
// and failing the parse would hand every caller a zero config: a
// single key from a newer release would silently strip driver, model
// and brief from a coordinator an older binary spawns.
func parseCoordinatorTOML(content string) (CoordinatorConfig, []string, error) {
	entries, err := sporetoml.ParseSection(content, "coordinator")
	if err != nil {
		return CoordinatorConfig{}, nil, err
	}
	cfg, warnings := coordinatorFromEntries(entries)
	return cfg, warnings, nil
}

func coordinatorFromEntries(entries []sporetoml.Entry) (CoordinatorConfig, []string) {
	var cfg CoordinatorConfig
	var warnings []string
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
		case "inbox_watchdog_escalate_after":
			n, err := strconv.Atoi(e.Value)
			if err != nil || n < 1 {
				warnings = append(warnings, fmt.Sprintf(
					"line %d: ignoring inbox_watchdog_escalate_after = %q: want an integer >= 1",
					e.Line, e.Value))
				continue
			}
			cfg.InboxWatchdogEscalateAfter = n
		case "soft_cap", "hard_cap":
			n, err := strconv.Atoi(e.Value)
			if err != nil || n < 1 {
				warnings = append(warnings, fmt.Sprintf(
					"line %d: ignoring %s = %q: want an integer >= 1", e.Line, e.Key, e.Value))
				continue
			}
			if e.Key == "soft_cap" {
				cfg.SoftCap = n
			} else {
				cfg.HardCap = n
			}
		default:
			warnings = append(warnings, fmt.Sprintf(
				"line %d: ignoring unknown key %q in [coordinator]", e.Line, e.Key))
		}
	}
	return cfg, warnings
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
	base, _ := coordinatorFromEntries(entries)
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
