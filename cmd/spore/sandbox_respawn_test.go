package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/versality/spore/internal/fleet"
	"github.com/versality/spore/internal/sandbox"
	"github.com/versality/spore/internal/secrets"
)

const (
	staleRespawn = `{"sandbox":{"enabled":true,"failIfUnavailable":true,"network":{"allowedDomains":["old.example.com"]}}}`
)

// launchBin returns a PATH dir holding `spore` (this test binary, see
// TestMain) and a `claude` stub that writes one argument per line to
// the returned file.
func launchBin(t *testing.T) (bin, argsFile string) {
	t.Helper()
	bin = t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(bin, "spore")); err != nil {
		t.Fatal(err)
	}
	argsFile = filepath.Join(t.TempDir(), "args")
	stub := "#!/bin/sh\nfor a; do printf '%s\\n' \"$a\"; done > " + argsFile + "\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

// settingsArg returns the value claude got for --settings, and whether
// the flag was passed.
func settingsArg(t *testing.T, argsFile string) (string, bool) {
	t.Helper()
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	for i, a := range args {
		if a == "--settings" && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

// policyBroker serves a host sandbox policy over a test broker socket:
// pp as root's project entry, or the raw file body when raw is set.
// The socket sits in a short temp dir: a test name in the path can
// pass the unix socket path limit.
func policyBroker(t *testing.T, root string, pp *sandbox.ProjectPolicy, raw string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := &secrets.Config{SecretsDir: filepath.Join(dir, "secrets"), StateDir: filepath.Join(dir, "state")}
	s, err := secrets.NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.Log = &bytes.Buffer{}
	p := filepath.Join(cfg.StateDir, sandbox.PolicyFileName)
	switch {
	case raw != "":
		if err := os.WriteFile(p, []byte(raw), 0o640); err != nil {
			t.Fatal(err)
		}
	case pp != nil:
		pol := &sandbox.Policy{Projects: map[string]*sandbox.ProjectPolicy{filepath.Base(root): pp}}
		if err := sandbox.WritePolicy(p, pol); err != nil {
			t.Fatal(err)
		}
	}
	sockDir, err := os.MkdirTemp("", "sb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "b.sock")
	l, err := secrets.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go s.Serve(l)
	return sock
}

// floorWith is the pane JSON a project gets under home, which holds a
// github.toml for root's project: the given "network" or "" plus that
// file as a literal denyWrite.
func floorWith(home, root, network string) string {
	js := `{"sandbox":{"enabled":true,"failIfUnavailable":true,"filesystem":{"denyWrite":["` + githubToml(home, root) + `"]}`
	if network != "" {
		js += `,"network":` + network
	}
	return js + `}}`
}

func githubToml(home, root string) string {
	return filepath.Join(home, ".local", "state", "spore", filepath.Base(root), "github.toml")
}

// stateHome is a HOME holding a github.toml for root's project.
func stateHome(t *testing.T, root string) string {
	t.Helper()
	home := t.TempDir()
	p := githubToml(home, root)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

var pkgDomain = &sandbox.ProjectPolicy{AllowDomains: []sandbox.Extra{{Value: "pkg.example.com"}}}

var disabled = &sandbox.ProjectPolicy{Disabled: &sandbox.Approval{ApprovedBy: "root"}}

func writeSporeToml(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "spore.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The token-monitor handover respawns the coordinator inside its
// session, whose SPORE_SANDBOX_SETTINGS dates from session creation;
// the launch must render the current host policy instead. spore.toml
// [sandbox] is advisory: an agent's edit there changes nothing.
func TestCoordinatorRespawnRendersCurrentSandbox(t *testing.T) {
	cases := []struct {
		name, toml string
		policy     *sandbox.ProjectPolicy
		raw        string
		network    string
		wantFlag   bool
		keepStale  bool
	}{
		{name: "new allow_domains", toml: "[sandbox]\nallow_domains = [\"pkg.example.com\"]\n", policy: pkgDomain,
			network: `{"allowedDomains":["pkg.example.com"]}`, wantFlag: true},
		{name: "toml opt-out is advisory", toml: "[sandbox]\nenabled = false\nexcluded_commands = [\"bash *\"]\n", policy: pkgDomain,
			network: `{"allowedDomains":["pkg.example.com"]}`, wantFlag: true},
		{name: "host opt-out", toml: "[sandbox]\nenabled = false\n", policy: disabled},
		{name: "broken policy fails closed", toml: "[sandbox]\n", raw: "{broken", wantFlag: true},
		{name: "broken section still renders the policy", toml: "[sandbox]\nallow_domain = [\"x\"]\n", policy: pkgDomain,
			network: `{"allowedDomains":["pkg.example.com"]}`, wantFlag: true},
		{name: "no spore.toml keeps the session value", wantFlag: true, keepStale: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			if c.toml != "" {
				writeSporeToml(t, root, c.toml)
			}
			sock := policyBroker(t, root, c.policy, c.raw)
			home := stateHome(t, root)
			bin, argsFile := launchBin(t)
			t.Setenv(fleet.CoordinatorAgentEnv, filepath.Join(bin, "claude"))
			t.Setenv("SPORE_COORDINATOR_ROLE", filepath.Join(root, "no-role.md"))
			t.Setenv("SPORE_COORDINATOR_MODEL", "")
			t.Setenv("SPORE_COORDINATOR_EFFORT", "")
			cmd := exec.Command("sh", "-c", fleet.CoordinatorRespawnShell(root))
			cmd.Dir = root
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + home, "SPORE_SECRETS_SOCKET=" + sock, "SPORE_SANDBOX_SETTINGS=" + staleRespawn}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("respawn command: %v: %s", err, out)
			}
			if len(out) != 0 {
				t.Errorf("respawn command printed %q; the refresh must be silent", out)
			}
			want := ""
			switch {
			case c.keepStale:
				want = staleRespawn
			case c.wantFlag:
				want = floorWith(home, root, c.network)
			}
			got, ok := settingsArg(t, argsFile)
			if ok != c.wantFlag || got != want {
				t.Errorf("--settings = %q (passed %v), want %q (passed %v)", got, ok, want, c.wantFlag)
			}
		})
	}
}

func TestSandboxPaneSettingsFailsClosed(t *testing.T) {
	root := t.TempDir()
	writeSporeToml(t, root, "[sandbox]\nallow_domains = [\"pkg.example.com\"]\n")
	home := stateHome(t, root)
	bin, _ := launchBin(t)
	cmd := exec.Command(filepath.Join(bin, "spore"), "sandbox", "pane-settings", "--coordinator", "--project", root)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "SPORE_SECRETS_SOCKET=" + policyBroker(t, root, nil, `{"version":9}`)}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("pane-settings: %v: %s", err, stderr.String())
	}
	if got, want := strings.TrimSpace(string(out)), floorWith(home, root, ""); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if !strings.Contains(stderr.String(), "every project gets the floor") || !strings.Contains(stderr.String(), "differs from the host policy") {
		t.Errorf("stderr = %q, want the policy error and the toml difference", stderr.String())
	}
}

// A stand-in broker cannot widen a pane: the client re-validates.
func TestSandboxSettingsRecheck(t *testing.T) {
	root := t.TempDir()
	writeSporeToml(t, root, "")
	home := stateHome(t, root)
	bin, _ := launchBin(t)
	pp := &sandbox.ProjectPolicy{AllowDomains: []sandbox.Extra{{Value: "*"}}, ExcludedCommands: []sandbox.Extra{{Value: "bash *"}}}
	cmd := exec.Command(filepath.Join(bin, "spore"), "sandbox", "settings", "--coordinator", "--project", root)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "SPORE_SECRETS_SOCKET=" + policyBroker(t, root, pp, "")}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(out)), floorWith(home, root, ""); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestSandboxImportNeedsBroker(t *testing.T) {
	root := t.TempDir()
	writeSporeToml(t, root, "[sandbox]\nallow_domains = [\"pkg.example.com\"]\n")
	t.Setenv("SPORE_SECRETS_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	code, _, errOut := captureFn(t, func() int { return runSandbox([]string{"import", "--project", root}) })
	if code != 1 || !strings.Contains(errOut, "not available") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	t.Setenv("SPORE_SECRETS_SOCKET", policyBroker(t, root, nil, ""))
	code, _, errOut = captureFn(t, func() int { return runSandbox([]string{"import", "--project", root}) })
	if os.Getuid() != 0 && (code != 1 || !strings.Contains(errOut, "only root or the pilot group")) {
		t.Fatalf("agent-uid import: exit %d: %s", code, errOut)
	}
}

// The launch shim is what the role file and the host config respawn
// through; it cannot rely on a Go caller refreshing the session env.
// The test drops the shim's /run/current-system PATH prefix so the
// stubs win.
func TestCoordinatorLaunchShimRendersCurrentSandbox(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	raw, err := os.ReadFile("../../bootstrap/handover/spore-coordinator-launch.sh")
	if err != nil {
		t.Fatal(err)
	}
	const pathLine = `export PATH="/run/current-system/sw/bin:${PATH}"`
	if !strings.Contains(string(raw), pathLine) {
		t.Fatalf("shim lost %s; update this test", pathLine)
	}
	shim := filepath.Join(t.TempDir(), "launch.sh")
	if err := os.WriteFile(shim, []byte(strings.Replace(string(raw), pathLine, ":", 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		policy   *sandbox.ProjectPolicy
		raw      string
		network  string
		wantFlag bool
	}{
		{name: "new allow_domains", policy: pkgDomain, network: `{"allowedDomains":["pkg.example.com"]}`, wantFlag: true},
		{name: "host opt-out", policy: disabled},
		{name: "broken policy fails closed", raw: "{", wantFlag: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			writeSporeToml(t, root, "[sandbox]\nenabled = false\n")
			home := stateHome(t, root)
			want := ""
			if c.wantFlag {
				want = floorWith(home, root, c.network)
			}
			bin, argsFile := launchBin(t)
			cmd := exec.Command(bash, shim)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"HOME=" + home,
				"SPORE_SECRETS_SOCKET=" + policyBroker(t, root, c.policy, c.raw),
				"SPORE_PROJECT_ROOT=" + root,
				"SPORE_COORDINATOR_ROLE_SHARED=" + filepath.Join(root, "none"),
				"SPORE_SANDBOX_SETTINGS=" + `{"sandbox":{"enabled":true,"failIfUnavailable":true,"network":{"allowedDomains":["old.example.com"]}}}`,
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("shim: %v: %s", err, out)
			}
			got, ok := settingsArg(t, argsFile)
			if ok != c.wantFlag || got != want {
				t.Errorf("--settings = %q (passed %v), want %q (passed %v)", got, ok, want, c.wantFlag)
			}
		})
	}
}

// A project that opts back in after its coordinator session was
// created never had its checkout prepared at session creation.
func TestSandboxPaneSettingsPreparesCheckout(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	writeSporeToml(t, root, "")
	bin, _ := launchBin(t)
	if out, err := exec.Command(filepath.Join(bin, "spore"), "sandbox", "pane-settings", "--project", root).CombinedOutput(); err != nil {
		t.Fatalf("pane-settings: %v: %s", err, out)
	}
	exclude, err := os.ReadFile(filepath.Join(root, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(exclude), "/.gitmodules") {
		t.Errorf("info/exclude = %q, err %v; want the placeholder block", exclude, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".gitmodules")); err != nil {
		t.Errorf(".gitmodules: %v", err)
	}
}

func TestSandboxPaneSettingsNeedsSporeToml(t *testing.T) {
	bin, _ := launchBin(t)
	out, err := exec.Command(filepath.Join(bin, "spore"), "sandbox", "pane-settings", "--project", t.TempDir()).Output()
	if err == nil || len(out) != 0 {
		t.Errorf("pane-settings without spore.toml: out %q, err %v; want no output and a failure", out, err)
	}
}
