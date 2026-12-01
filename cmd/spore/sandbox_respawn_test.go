package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/versality/spore/internal/fleet"
)

const (
	staleSandbox = `{"sandbox":{"enabled":true,"failIfUnavailable":true}}`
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

func writeSporeToml(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "spore.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The token-monitor handover respawns the coordinator inside its
// session, whose SPORE_SANDBOX_SETTINGS dates from session creation;
// the launch must use the current spore.toml instead.
func TestCoordinatorRespawnRendersCurrentSandbox(t *testing.T) {
	cases := []struct {
		name, toml string
		want       string
		wantFlag   bool
	}{
		{"new allow_domains", "[sandbox]\nallow_domains = [\"pkg.example.com\"]\n",
			`{"sandbox":{"enabled":true,"failIfUnavailable":true,"network":{"allowedDomains":["pkg.example.com"]}}}`, true},
		{"opted out", "[sandbox]\nenabled = false\n", "", false},
		{"broken section fails closed", "[sandbox]\nallow_domain = [\"x\"]\n", staleSandbox, true},
		{"no spore.toml keeps the session value", "", staleRespawn, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			if c.toml != "" {
				writeSporeToml(t, root, c.toml)
			}
			bin, argsFile := launchBin(t)
			t.Setenv(fleet.CoordinatorAgentEnv, filepath.Join(bin, "claude"))
			t.Setenv("SPORE_COORDINATOR_ROLE", filepath.Join(root, "no-role.md"))
			t.Setenv("SPORE_COORDINATOR_MODEL", "")
			t.Setenv("SPORE_COORDINATOR_EFFORT", "")
			cmd := exec.Command("sh", "-c", fleet.CoordinatorRespawnShell(root))
			cmd.Dir = root
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "SPORE_SANDBOX_SETTINGS=" + staleRespawn}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("respawn command: %v: %s", err, out)
			}
			if len(out) != 0 {
				t.Errorf("respawn command printed %q; the refresh must be silent", out)
			}
			got, ok := settingsArg(t, argsFile)
			if ok != c.wantFlag || got != c.want {
				t.Errorf("--settings = %q (passed %v), want %q (passed %v)", got, ok, c.want, c.wantFlag)
			}
		})
	}
}

func TestSandboxPaneSettingsFailsClosed(t *testing.T) {
	root := t.TempDir()
	writeSporeToml(t, root, "[sandbox]\nenabled = maybe\n")
	bin, _ := launchBin(t)
	cmd := exec.Command(filepath.Join(bin, "spore"), "sandbox", "pane-settings", "--project", root)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("pane-settings: %v: %s", err, stderr.String())
	}
	if got := strings.TrimSpace(string(out)); got != staleSandbox {
		t.Errorf("stdout = %q, want %q", got, staleSandbox)
	}
	if !strings.Contains(stderr.String(), "sandbox stays on") {
		t.Errorf("stderr = %q, want a warning", stderr.String())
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
		name, toml string
		want       string
		wantFlag   bool
	}{
		{"new allow_domains", "[sandbox]\nallow_domains = [\"pkg.example.com\"]\n",
			`{"sandbox":{"enabled":true,"failIfUnavailable":true,"network":{"allowedDomains":["pkg.example.com"]}}}`, true},
		{"opted out", "[sandbox]\nenabled = false\n", "", false},
		{"broken section fails closed", "[sandbox]\nenabled = maybe\n", staleSandbox, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			writeSporeToml(t, root, c.toml)
			bin, argsFile := launchBin(t)
			cmd := exec.Command(bash, shim)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"SPORE_PROJECT_ROOT=" + root,
				"SPORE_COORDINATOR_ROLE_SHARED=" + filepath.Join(root, "none"),
				"SPORE_SANDBOX_SETTINGS=" + `{"sandbox":{"enabled":true,"failIfUnavailable":true,"network":{"allowedDomains":["old.example.com"]}}}`,
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("shim: %v: %s", err, out)
			}
			got, ok := settingsArg(t, argsFile)
			if ok != c.wantFlag || got != c.want {
				t.Errorf("--settings = %q (passed %v), want %q (passed %v)", got, ok, c.want, c.wantFlag)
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
