package fleet

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	spore "github.com/versality/spore"
	"github.com/versality/spore/internal/task"
)

// stubAgent writes an executable called name that prints its last
// argument when that argument follows "--", else "BARE".
func stubAgent(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	stub := `#!/bin/sh
prev= last=
for a; do prev=$last; last=$a; done
if [ "$prev" = -- ]; then printf '%s' "$last"; else printf BARE; fi
`
	if err := os.WriteFile(path, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// runPane runs a pane command with no spore, so only the role part of
// it matters.
func runPane(t *testing.T, dir, cmd string) string {
	t.Helper()
	sh, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat not available")
	}
	grep, err := exec.LookPath("grep")
	if err != nil {
		t.Skip("grep not available")
	}
	bin := t.TempDir()
	for name, path := range map[string]string{"cat": cat, "grep": grep} {
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	c := exec.Command(sh, "-c", cmd)
	c.Dir = dir
	c.Env = []string{"PATH=" + bin}
	out, err := c.Output()
	if err != nil {
		t.Fatalf("pane command: %v: %s", err, cmd)
	}
	return string(out)
}

func captureRoleWarnings(t *testing.T) *strings.Builder {
	t.Helper()
	var warn strings.Builder
	prev := roleWarnings
	roleWarnings = io.Writer(&warn)
	t.Cleanup(func() { roleWarnings = prev })
	return &warn
}

func writeRoleFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCoordinatorLaunchRole(t *testing.T) {
	bundled := strings.TrimRight(string(spore.BundledCoordinatorRole), "\n")
	cases := []struct {
		name string
		// files are written under the project root; role is the
		// SPORE_COORDINATOR_ROLE value relative to it.
		files      map[string]string
		role       string
		want, warn string
	}{
		{name: "no role file", want: bundled, warn: "using the bundled coordinator role"},
		{name: "project file", files: map[string]string{"bootstrap/coordinator/role.md": "PROJECT"}, want: "PROJECT"},
		{name: "override", files: map[string]string{"brief.md": "OVERRIDE"}, role: "brief.md", want: "OVERRIDE"},
		{name: "missing override", role: "gone.md", want: "BARE", warn: "gone.md is missing"},
		{name: "empty override", files: map[string]string{"brief.md": ""}, role: "brief.md", want: "BARE", warn: "brief.md is empty"},
		{name: "blank override", files: map[string]string{"brief.md": " \n\t\n"}, role: "brief.md", want: "BARE", warn: "brief.md is empty"},
		{name: "blank project file", files: map[string]string{"bootstrap/coordinator/role.md": "\n\n  \n"}, want: "BARE", warn: "role.md is empty"},
		{name: "empty project file", files: map[string]string{"bootstrap/coordinator/role.md": ""}, want: "BARE", warn: "role.md is empty"},
		{name: "bootstrap is a script", files: map[string]string{"bootstrap": "#!/bin/sh\n"}, want: bundled, warn: "using the bundled"},
	}
	for _, agent := range []string{"claude", "codex"} {
		for _, c := range cases {
			t.Run(agent+"/"+c.name, func(t *testing.T) {
				warn := captureRoleWarnings(t)
				root := t.TempDir()
				for name, body := range c.files {
					writeRoleFile(t, filepath.Join(root, name), body)
				}
				role := c.role
				if role == "" {
					role = "bootstrap/coordinator/role.md"
				}
				cmd, err := coordinatorLaunchCommand(root, stubAgent(t, agent), filepath.Join(root, role), task.AgentSettings{})
				if err != nil {
					t.Fatal(err)
				}
				if got := runPane(t, root, cmd); got != c.want {
					t.Errorf("agent got %.80q, want %.80q", got, c.want)
				}
				if c.warn == "" && warn.Len() != 0 {
					t.Errorf("unexpected warning %q", warn.String())
				}
				if !strings.Contains(warn.String(), c.warn) {
					t.Errorf("warnings = %q, want %q", warn.String(), c.warn)
				}
			})
		}
	}
}

// A pane restarted with its original command picks up a role file the
// project gained since.
func TestCoordinatorLaunchRoleAddedLater(t *testing.T) {
	captureRoleWarnings(t)
	root := t.TempDir()
	role := filepath.Join(root, "bootstrap", "coordinator", "role.md")
	cmd, err := coordinatorLaunchCommand(root, stubAgent(t, "claude"), role, task.AgentSettings{})
	if err != nil {
		t.Fatal(err)
	}
	writeRoleFile(t, role, "PROJECT")
	if got := runPane(t, root, cmd); got != "PROJECT" {
		t.Errorf("agent got %.80q, want PROJECT", got)
	}
}

// A launcher resolves the role itself: handing it the bundled body as
// an argument would break a launcher or stub that reads its arguments.
func TestCoordinatorLaunchRoleLeavesLaunchersAlone(t *testing.T) {
	warn := captureRoleWarnings(t)
	root := t.TempDir()
	role := filepath.Join(root, "bootstrap", "coordinator", "role.md")
	cmd, err := coordinatorLaunchCommand(root, "sleep 30", role, task.AgentSettings{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmd, "coordinator.md") || warn.Len() != 0 {
		t.Errorf("cmd = %q, warnings %q; want the plain launcher command", cmd, warn.String())
	}
}
