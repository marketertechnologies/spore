// Package sandbox renders spore's Claude Code sandbox settings: the
// host-wide floor shipped in the managed drop-in, and the per-pane
// `--settings` JSON that turns the sandbox on for one project. See
// docs/sandbox.md for the behaviour each key was verified against.
package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/versality/spore/internal/sporetoml"
)

// EnvVar carries the pane settings JSON into each spore tmux session.
// Every claude launcher appends `--settings "$SPORE_SANDBOX_SETTINGS"`
// when it is set. Coordinator launches re-render it first (RefreshShell
// and spore-coordinator-launch), since the coordinator is respawned
// inside its long-lived session.
const EnvVar = "SPORE_SANDBOX_SETTINGS"

// DefaultDomains is what sandboxed commands on every spore host may
// reach. The host policy adds more per project.
var DefaultDomains = []string{
	"api.anthropic.com",
	"github.com",
	"api.github.com",
	"codeload.github.com",
	"objects.githubusercontent.com",
	"raw.githubusercontent.com",
	"proxy.golang.org",
	"sum.golang.org",
	"cache.nixos.org",
	"channels.nixos.org",
	"registry.npmjs.org",
	"registry.yarnpkg.com",
	"rubygems.org",
	"index.rubygems.org",
}

// DefaultAllowWrite holds the tool caches agents write besides the
// task worktree and $TMPDIR, which Claude Code allows on its own.
// ~/.local/state/spore carries inboxes and task state that `spore task`
// commands write. These floor paths assume the default state dir: the
// floor is rendered once into the host-wide managed drop-in, which
// cannot see a pane's XDG_STATE_HOME. A host that sets XDG_STATE_HOME
// adds its state dir through the host policy's allow_write and a
// Read(...) deny rule for its github-token.json files.
var DefaultAllowWrite = []string{
	"~/.cache",
	"~/go",
	"~/.local/state/spore",
}

// DefaultDenyRead is unreadable from every sandboxed command. Claude
// Code also folds Read(...) deny rules into this list. Bundler treats
// the masked ~/.bundle/config as empty (it skips a zero-size file
// without opening it), so registry credentials come from BUNDLE_<HOST>
// env instead (docs/sandbox.md).
var DefaultDenyRead = []string{
	"~/.config/spore",
	"~/.local/state/spore/*/github-token.json",
	"~/.ssh",
	"~/.claude/.credentials.json",
	"~/.bundle/config",
}

// DefaultDenyWrite stops a sandboxed command repointing the GitHub App
// config that the unsandboxed `spore gh` later loads. The runtime skips
// this glob on Linux, so panes also carry GithubTomlPaths.
var DefaultDenyWrite = []string{
	"~/.local/state/spore/*/github.toml",
}

// DefaultExcluded runs outside the sandbox: `spore gh` mints the App
// token from the key under ~/.config/spore. The PreToolUse guard limits
// `spore gh exec` to git and gh. `spore fleet exit` kills the calling
// pane's own tmux session, which a masked pane (WorkerPane) cannot do
// itself; the pattern has no wildcard and the command takes no
// arguments.
var DefaultExcluded = []string{"spore gh *", "spore fleet exit"}

// Managed is the sandbox block of the managed drop-in. It leaves
// `enabled` unset, so the sandbox is off for sessions spore did not
// launch and the host policy can opt a project out; every key here is
// a floor no lower settings tier can lift. Fields are in JSON key order.
type Managed struct {
	AllowUnsandboxedCommands bool       `json:"allowUnsandboxedCommands"`
	ExcludedCommands         []string   `json:"excludedCommands"`
	Filesystem               Filesystem `json:"filesystem"`
	Network                  Network    `json:"network"`
}

// Filesystem fields are in JSON key order.
type Filesystem struct {
	AllowWrite []string `json:"allowWrite,omitempty"`
	DenyRead   []string `json:"denyRead,omitempty"`
	DenyWrite  []string `json:"denyWrite,omitempty"`
}

// Network fields are in JSON key order. AllowAllUnixSockets is on
// because Linux cannot filter sockets by path and `nix develop` needs
// the nix daemon socket.
type Network struct {
	AllowAllUnixSockets bool     `json:"allowAllUnixSockets,omitempty"`
	AllowedDomains      []string `json:"allowedDomains,omitempty"`
	StrictAllowlist     bool     `json:"strictAllowlist,omitempty"`
}

// ManagedBlock returns the host-wide floor.
func ManagedBlock() *Managed {
	return &Managed{
		AllowUnsandboxedCommands: false,
		ExcludedCommands:         append([]string(nil), DefaultExcluded...),
		Filesystem: Filesystem{
			AllowWrite: append([]string(nil), DefaultAllowWrite...),
			DenyRead:   append([]string(nil), DefaultDenyRead...),
			DenyWrite:  append([]string(nil), DefaultDenyWrite...),
		},
		Network: Network{
			AllowAllUnixSockets: true,
			AllowedDomains:      append([]string(nil), DefaultDomains...),
			StrictAllowlist:     true,
		},
	}
}

// Config is a set of sandbox extras: a project's spore.toml [sandbox]
// section (advisory only) or a host policy entry resolved for a pane.
type Config struct {
	Enabled          bool
	AllowDomains     []string
	AllowWrite       []string
	ExcludedCommands []string
}

// Load reads [sandbox] from <projectRoot>/spore.toml. A missing file or
// section yields the sandbox on with no extras. The section is
// advisory: panes render from the host policy (HostPolicy), and
// `spore sandbox import` copies the section there on an operator's
// say-so.
func Load(projectRoot string) (Config, error) {
	c := Config{Enabled: true}
	entries, err := sporetoml.ReadSection(projectRoot, "sandbox")
	if err != nil {
		return c, fmt.Errorf("sandbox: %w", err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if seen[e.Key] {
			return c, fmt.Errorf("sandbox: line %d: duplicate key %q in [sandbox]", e.Line, e.Key)
		}
		seen[e.Key] = true
		var err error
		switch e.Key {
		case "enabled":
			c.Enabled, err = e.Bool()
		case "allow_domains":
			c.AllowDomains, err = e.Strings()
		case "allow_write":
			c.AllowWrite, err = e.Strings()
		case "excluded_commands":
			c.ExcludedCommands, err = e.Strings()
		default:
			err = fmt.Errorf("line %d: unknown key %q in [sandbox]", e.Line, e.Key)
		}
		if err != nil {
			return c, fmt.Errorf("sandbox: %w", err)
		}
	}
	return c, nil
}

// ErrNoHostPolicy means this host has no host policy source (no
// secrets broker): panes get the floor.
var ErrNoHostPolicy = errors.New("no host sandbox policy on this host (it needs the secrets broker)")

// HostPolicy fetches a project's effective host policy entry by
// project name. The secrets package sets it (a broker round trip); nil
// means no source, as in tests that do not link the broker client.
var HostPolicy func(project string) (Effective, error)

// ProjectName is the name the host policy keys projectRoot by: the
// base name of its main checkout, so a linked worktree resolves to its
// project.
func ProjectName(projectRoot string) (string, error) {
	abs, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", fmt.Errorf("sandbox: %w", err)
	}
	if out, err := exec.Command("git", "-C", abs, "rev-parse", "--path-format=absolute", "--git-common-dir").Output(); err == nil {
		if common := strings.TrimSpace(string(out)); common != "" {
			if filepath.Base(common) != ".git" {
				return "", fmt.Errorf("sandbox: git common dir %q is not <checkout>/.git (submodule or separate git dir): no project name", common)
			}
			abs = filepath.Dir(common)
		}
	}
	name := filepath.Base(abs)
	if !ValidProjectName(name) {
		return "", fmt.Errorf("sandbox: bad project name %q", name)
	}
	return name, nil
}

// Resolve returns the host policy entry projectRoot's panes get. It
// fails closed: with no source, a broken policy or a failed fetch it
// returns the floor. The error is for the caller to report: a fetch
// failure, values the policy dropped, or a spore.toml [sandbox]
// section that differs from what the pane gets.
func Resolve(projectRoot string) (Effective, error) {
	toml, tomlErr := Load(projectRoot)
	name, err := ProjectName(projectRoot)
	if err != nil {
		return Floor(), err
	}
	e := Floor()
	if HostPolicy == nil {
		err = ErrNoHostPolicy
	} else {
		var got Effective
		if got, err = HostPolicy(name); err == nil {
			home, _ := os.UserHomeDir()
			e = got.Recheck(home)
		}
	}
	var msgs []string
	if err != nil && !errors.Is(err, ErrNoHostPolicy) {
		msgs = append(msgs, err.Error()+"; sandbox on without extras")
	}
	msgs = append(msgs, e.Problems...)
	if tomlErr != nil {
		msgs = append(msgs, tomlErr.Error())
	} else if d := Differences(toml, e); len(d) > 0 {
		why := "differs from the host policy"
		if errors.Is(err, ErrNoHostPolicy) {
			why = "has no effect: " + ErrNoHostPolicy.Error()
		}
		msgs = append(msgs, fmt.Sprintf("spore.toml [sandbox] %s (%s); it is advisory, the operator imports it with `spore sandbox import --project %s`", why, strings.Join(d, "; "), projectRoot))
	}
	if len(msgs) == 0 {
		return e, nil
	}
	return e, errors.New(strings.Join(msgs, "; "))
}

type paneTop struct {
	Sandbox paneSandbox `json:"sandbox"`
}

// paneSandbox fields are in JSON key order.
type paneSandbox struct {
	Enabled           bool        `json:"enabled"`
	ExcludedCommands  []string    `json:"excludedCommands,omitempty"`
	FailIfUnavailable bool        `json:"failIfUnavailable"`
	Filesystem        *Filesystem `json:"filesystem,omitempty"`
	Network           *Network    `json:"network,omitempty"`
}

// PaneSettings renders the `--settings` JSON for a pane with extras c
// and the literal denyWrite paths, or "" when c turns the sandbox off.
// Flag settings sit above user and project settings, and
// strictAllowlist ignores project-tier domains, so the extras ride
// here.
func PaneSettings(c Config, denyRead, denyWrite []string) (string, error) {
	if !c.Enabled {
		return "", nil
	}
	s := paneSandbox{Enabled: true, FailIfUnavailable: true, ExcludedCommands: c.ExcludedCommands}
	if len(c.AllowWrite) > 0 || len(denyRead) > 0 || len(denyWrite) > 0 {
		s.Filesystem = &Filesystem{AllowWrite: c.AllowWrite, DenyRead: denyRead, DenyWrite: denyWrite}
	}
	if len(c.AllowDomains) > 0 {
		s.Network = &Network{AllowedDomains: c.AllowDomains}
	}
	b, err := json.Marshal(paneTop{Sandbox: s})
	if err != nil {
		return "", fmt.Errorf("sandbox: %w", err)
	}
	return string(b), nil
}

// GithubTomlPaths lists every existing github.toml under the spore
// state dir as a literal path. The floor's glob entry is dropped on
// Linux, where the sandbox runtime skips write globs, so panes carry
// these instead. Only existing files: for an absent path the runtime
// mounts an empty read-only dir over the first missing parent, which
// would hide a project's whole state dir. A symlinked github.toml is
// listed together with its target.
func GithubTomlPaths() []string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		base = filepath.Join(home, ".local", "state")
	}
	matches, _ := filepath.Glob(filepath.Join(base, "spore", "*", "github.toml"))
	var out []string
	for _, m := range matches {
		if fi, err := os.Lstat(m); err != nil || (!fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0) {
			continue
		}
		real, err := filepath.EvalSymlinks(m)
		if err != nil {
			continue
		}
		if fi, err := os.Stat(real); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, m)
		if real != m {
			out = append(out, real)
		}
	}
	sort.Strings(out)
	return out
}

// PaneKind says which pane the settings are for.
type PaneKind int

const (
	// WorkerPane is a worker or role pane (engineer, reviewer): it never
	// needs the tmux server, so the host control sockets are masked.
	WorkerPane PaneKind = iota
	// CoordinatorPane keeps the tmux socket: the coordinator spawns and
	// nudges workers through tmux from its own Bash calls. This is a
	// residual gap (docs/sandbox.md).
	CoordinatorPane
)

// hostSocketPaths are fixed host control sockets (container engines,
// the system and user buses, the systemd managers, key agents) that a
// masked pane must not reach. Entries under "$RUN/" resolve against
// $XDG_RUNTIME_DIR or /run/user/<uid>. The list is best effort: Linux
// cannot filter unix sockets by path, so any socket not named here (the
// nix daemon's, a database's, one in a custom location) stays open.
var hostSocketPaths = []string{
	"/run/docker.sock", "/var/run/docker.sock", "/run/podman", "/run/containerd",
	"/run/crio", "/run/dbus/system_bus_socket", "/run/systemd/private",
	"$RUN/docker.sock", "$RUN/podman", "$RUN/containerd", "$RUN/bus",
	"$RUN/systemd/private", "$RUN/gnupg", "$RUN/ssh-agent.socket", "$RUN/keyring",
}

// HostControlSockets lists the existing paths a worker pane must not
// reach: the tmux socket directories and the other host control
// sockets, where a connect runs a command outside the sandbox
// (`tmux new-window`, `docker run`, `systemd-run`) or uses a credential
// (`$SSH_AUTH_SOCK`, gpg-agent). Linux cannot filter unix sockets by
// path, so the paths ride as denyRead entries, which the runtime masks
// with a tmpfs (a directory) or /dev/null (a file). Only existing paths
// are listed; it creates nothing (EnsureTmuxDirs does, in the spawn
// path). tmux keeps its socket in a `tmux-<uid>` directory under
// $TMUX_TMPDIR or /tmp, and `-S` puts one anywhere ($TMUX names it). A
// `tmux-*` directory is masked whole; any other socket is masked as a
// file, so a socket in /tmp itself never takes /tmp with it. The paths
// come from the rendering process's environment, which for a spawn is
// the environment of the tmux client that creates the pane's session, so
// it addresses the same server.
func HostControlSockets() []string {
	return controlSockets(os.Getuid(), "/tmp", os.Getenv, hostSocketPaths)
}

// EnsureTmuxDirs creates the tmux socket directories (mode 0700, as
// tmux does) that a spawn is about to be masked over when they are
// absent, so a pane spawned before any tmux server ran on the host is
// still masked. Spawn paths call it before rendering; read-only renders
// do not. It returns a problem for each directory that exists but is
// not a real directory owned by the current user (a file, a symlink,
// someone else's): tmux would not use it, so the mask would cover the
// wrong object.
func EnsureTmuxDirs() []string {
	tmuxDir := fmt.Sprintf("tmux-%d", os.Getuid())
	var problems []string
	dirs := []string{filepath.Join("/tmp", tmuxDir)}
	if d := os.Getenv("TMUX_TMPDIR"); d != "" {
		dirs = append(dirs, filepath.Join(d, tmuxDir))
	}
	for _, dir := range dirs {
		if p := ensureDir(dir); p != "" {
			problems = append(problems, p)
		}
	}
	return problems
}

// ensureDir creates dir (mode 0700) when its parent exists and returns
// a problem when dir ends up as anything but a directory owned by the
// current user. A missing parent is not a problem: nothing to mask.
func ensureDir(dir string) string {
	if _, err := os.Stat(filepath.Dir(dir)); err != nil {
		return ""
	}
	_ = os.Mkdir(dir, 0o700)
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Sprintf("%s: %v", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Sprintf("%s is not a directory (%s): tmux cannot use it, the socket mask may miss the real server", dir, fi.Mode().Type())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Sprintf("%s is owned by uid %d: tmux cannot use it, the socket mask may miss the real server", dir, st.Uid)
	}
	return ""
}

func controlSockets(uid int, tmpRoot string, getenv func(string) string, fixed []string) []string {
	tmuxDir := fmt.Sprintf("tmux-%d", uid)
	run := getenv("XDG_RUNTIME_DIR")
	if run == "" {
		run = fmt.Sprintf("/run/user/%d", uid)
	}
	cand := []string{filepath.Join(tmpRoot, tmuxDir)}
	if d := getenv("TMUX_TMPDIR"); d != "" {
		cand = append(cand, filepath.Join(d, tmuxDir))
	}
	if t := getenv("TMUX"); t != "" {
		sock, _, _ := strings.Cut(t, ",")
		if filepath.IsAbs(sock) {
			if strings.HasPrefix(filepath.Base(filepath.Dir(sock)), "tmux-") {
				cand = append(cand, filepath.Dir(sock))
			} else {
				cand = append(cand, sock)
			}
		}
	}
	if a := getenv("SSH_AUTH_SOCK"); filepath.IsAbs(a) {
		cand = append(cand, a)
	}
	for _, p := range fixed {
		if rest, ok := strings.CutPrefix(p, "$RUN/"); ok {
			p = filepath.Join(run, rest)
		}
		cand = append(cand, p)
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range cand {
		if seen[p] {
			continue
		}
		seen[p] = true
		if _, err := os.Lstat(p); err == nil {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// paneSockets is the masked set for a worker pane; a seam for tests.
var paneSockets = HostControlSockets

// PaneJSON renders the pane settings of projectRoot from the host
// policy, "" when the policy turns the sandbox off. Resolve's error is
// returned alongside the JSON for the caller to report; an error with
// "" JSON and the sandbox on means rendering itself failed.
func PaneJSON(projectRoot string, kind PaneKind) (string, error) {
	e, resolveErr := Resolve(projectRoot)
	var denyRead []string
	if kind == WorkerPane {
		denyRead = paneSockets()
	}
	js, err := PaneSettings(e.Config(), denyRead, GithubTomlPaths())
	if err != nil {
		return "", err
	}
	return js, resolveErr
}

// PaneEnv returns the `-e NAME=VALUE` tmux arguments that carry the
// project's pane settings, or nil when the sandbox is off. Errors are
// PaneJSON's.
func PaneEnv(projectRoot string, kind PaneKind) ([]string, error) {
	js, err := PaneJSON(projectRoot, kind)
	if js == "" {
		return nil, err
	}
	return []string{"-e", EnvVar + "=" + js}, err
}

// RefreshShell is a POSIX shell prelude that re-renders EnvVar from
// the host policy at exec time, so a pane respawned inside an existing
// tmux session does not reuse the value the session was created with.
// Only coordinator launches use it, and it renders the coordinator
// variant (--coordinator: tmux stays reachable); worker and role panes
// are always new sessions, so they take the value rendered at spawn. It
// leaves the inherited value alone when spore is not on PATH or cannot
// render (an older spore without the subcommand, no spore.toml), and
// clears it when the policy turns the sandbox off. stderr is dropped:
// the agent takes the pane over right away.
func RefreshShell(projectRoot string) string {
	return `if command -v spore >/dev/null 2>&1 && _spore_sb=$(spore sandbox pane-settings --coordinator --project ` +
		shellQuote(projectRoot) + ` 2>/dev/null); then if [ -n "$_spore_sb" ]; then export ` + EnvVar +
		`="$_spore_sb"; else unset ` + EnvVar + `; fi; fi; `
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// PlaceholderPaths are the names Claude Code 2.1.329 mounts over
// inside a sandboxed checkout when they do not exist, so a sandboxed
// command cannot create them. The placeholders are character devices:
// git lists them as untracked and `git add -A` fails on them.
var PlaceholderPaths = []string{
	".bash_profile", ".bashrc", ".profile", ".zprofile", ".zshrc",
	".gitconfig", ".gitmodules", ".ripgreprc", ".mcp.json", ".idea", ".vscode",
	".claude/agents", ".claude/commands", ".claude/hooks", ".claude/launch.json",
	".claude/loop.md", ".claude/output-styles", ".claude/routines",
	".claude/scheduled_tasks.json", ".claude/settings.json",
	".claude/settings.local.json", ".claude/skills", ".claude/workflows",
}

const (
	excludeBegin = "# BEGIN spore sandbox placeholders"
	excludeEnd   = "# END spore sandbox placeholders"
)

// PrepareCheckout adapts a git checkout to the sandbox: it adds the
// placeholder names to <git-common-dir>/info/exclude as root-anchored
// patterns, and creates an empty .gitmodules when missing, since libgit2
// (and so `nix develop` on a git flake) fails on the unreadable
// placeholder. Tracked files are unaffected by the excludes. Idempotent.
func PrepareCheckout(dir string) error {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return fmt.Errorf("sandbox: git common dir of %s: %w", dir, err)
	}
	exclude := filepath.Join(strings.TrimSpace(string(out)), "info", "exclude")
	if err := writeExcludeBlock(exclude); err != nil {
		return err
	}
	gm := filepath.Join(dir, ".gitmodules")
	if _, err := os.Lstat(gm); os.IsNotExist(err) {
		if err := os.WriteFile(gm, nil, 0o644); err != nil {
			return fmt.Errorf("sandbox: %w", err)
		}
	}
	return nil
}

func writeExcludeBlock(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("sandbox: %w", err)
	}
	var b strings.Builder
	b.WriteString(excludeBegin + "\n")
	for _, p := range PlaceholderPaths {
		b.WriteString("/" + p + "\n")
	}
	b.WriteString(excludeEnd + "\n")
	block := b.String()

	text := string(raw)
	if start := strings.Index(text, excludeBegin); start >= 0 {
		end := strings.Index(text[start:], excludeEnd)
		if end < 0 {
			return fmt.Errorf("sandbox: %s: %q without %q", path, excludeBegin, excludeEnd)
		}
		end += start + len(excludeEnd)
		if end < len(text) && text[end] == '\n' {
			end++
		}
		text = text[:start] + block + text[end:]
	} else {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += block
	}
	if text == string(raw) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	return os.WriteFile(path, []byte(text), 0o644)
}
