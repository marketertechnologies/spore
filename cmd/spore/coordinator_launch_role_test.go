package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	spore "github.com/versality/spore"
)

// The shim reads the role itself and asks `spore coordinator
// role-brief` for the bundled one. PATH holds only the stubs and cat,
// so no host spore leaks in; the shim's /run/current-system prefix is
// dropped for the same reason.
func TestCoordinatorLaunchShimRole(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat not available")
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

	bundled := strings.TrimRight(string(spore.BundledCoordinatorRole), "\n")
	const own = "bootstrap/coordinator/role.md"
	cases := []struct {
		name string
		// files are written under the project root. role is
		// SPORE_COORDINATOR_ROLE relative to it; "" means the project's
		// own path, "unset" leaves the variable out.
		files map[string]string
		// dangling is a path under the root made a broken symlink.
		dangling string
		// unsearchable is a directory under the root made mode 0.
		unsearchable string
		role         string
		// relative passes role as written, not joined to the root.
		relative bool
		shared   string
		// spore is "" for this build, "none" or "old".
		spore  string
		want   string
		stderr string
	}{
		{name: "no role file", want: bundled, stderr: "using the coordinator role bundled in spore"},
		{name: "role variable unset", role: "unset", want: bundled, stderr: "bundled in spore"},
		{name: "project file", files: map[string]string{own: "PROJECT\n"}, want: "PROJECT"},
		{name: "project file, variable unset", role: "unset", files: map[string]string{own: "PROJECT\n"}, want: "PROJECT"},
		{name: "override", files: map[string]string{"brief.md": "OVERRIDE\n", own: "PROJECT\n"}, role: "brief.md", want: "OVERRIDE"},
		{name: "shared and project", shared: "SHARED", files: map[string]string{own: "PROJECT"}, want: "SHARED\n\nPROJECT"},
		{name: "shared and no role file", shared: "SHARED", want: "SHARED\n\n" + bundled, stderr: "bundled in spore"},
		{name: "missing override", role: "gone.md", stderr: "gone.md is missing, unreadable or blank"},
		{name: "empty override", files: map[string]string{"brief.md": ""}, role: "brief.md", stderr: "brief.md is missing, unreadable or blank"},
		{name: "blank override", shared: "SHARED", files: map[string]string{"brief.md": " \n\t\n"}, role: "brief.md",
			want: "SHARED\n\n", stderr: "brief.md is missing, unreadable or blank"},
		{name: "empty project file", files: map[string]string{own: ""}, stderr: "role.md is missing, unreadable or blank"},
		{name: "another project's missing role", role: "other/" + own, stderr: "is missing, unreadable or blank"},
		{name: "dangling coordinator dir", dangling: "bootstrap/coordinator", stderr: "bootstrap/coordinator is a dangling symlink"},
		{name: "dangling bootstrap dir", dangling: "bootstrap", stderr: "bootstrap is a dangling symlink"},
		{name: "dangling project file", dangling: own, stderr: "role.md is a dangling symlink"},
		{name: "unsearchable coordinator dir", files: map[string]string{own: "PROJECT"}, unsearchable: "bootstrap/coordinator",
			stderr: "bootstrap/coordinator cannot be searched"},
		{name: "unsearchable bootstrap dir", files: map[string]string{own: "PROJECT"}, unsearchable: "bootstrap",
			stderr: "bootstrap cannot be searched"},
		{name: "relative own path, no file", role: own, relative: true, want: bundled, stderr: "bundled in spore"},
		{name: "relative override", role: "brief.md", relative: true, files: map[string]string{"brief.md": "OVERRIDE"}, want: "OVERRIDE"},
		{name: "no spore", spore: "none", stderr: "spore cannot print its bundled role"},
		{name: "old spore", spore: "old", stderr: "spore cannot print its bundled role"},
		{name: "no spore, project file", spore: "none", files: map[string]string{own: "PROJECT"}, want: "PROJECT"},
	}
	for _, provider := range []string{"claude", "codex"} {
		for _, c := range cases {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				root := t.TempDir()
				for name, body := range c.files {
					p := filepath.Join(root, name)
					if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if c.dangling != "" {
					p := filepath.Join(root, c.dangling)
					if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(filepath.Join(root, "nowhere"), p); err != nil {
						t.Fatal(err)
					}
				}
				if c.unsearchable != "" {
					if os.Getuid() == 0 {
						t.Skip("root searches any directory")
					}
					p := filepath.Join(root, c.unsearchable)
					if err := os.Chmod(p, 0); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
				}
				bin, argsFile := launchBin(t)
				if err := os.Symlink(cat, filepath.Join(bin, "cat")); err != nil {
					t.Fatal(err)
				}
				// The prompt is the last argument; NUL ends each one so
				// a multi-line prompt stays whole. codex also gets
				// `app-server daemon` calls, which record nothing.
				stub := "#!/bin/sh\n[ \"$1\" = app-server ] && exit 0\nfor a; do printf '%s\\0' \"$a\"; done > " + argsFile + "\n"
				for _, agent := range []string{"claude", "codex"} {
					if err := os.WriteFile(filepath.Join(bin, agent), []byte(stub), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if c.spore != "" {
					if err := os.Remove(filepath.Join(bin, "spore")); err != nil {
						t.Fatal(err)
					}
				}
				if c.spore == "old" {
					old := "#!/bin/sh\necho 'spore: unknown subcommand' >&2\nexit 2\n"
					if err := os.WriteFile(filepath.Join(bin, "spore"), []byte(old), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				shared := filepath.Join(t.TempDir(), "shared.md")
				if c.shared != "" {
					if err := os.WriteFile(shared, []byte(c.shared), 0o644); err != nil {
						t.Fatal(err)
					}
				}

				cmd := exec.Command(bash, shim)
				cmd.Dir = root
				cmd.Env = []string{
					"PATH=" + bin,
					"HOME=" + t.TempDir(),
					"SPORE_PROJECT_ROOT=" + root,
					"SPORE_COORDINATOR_PROVIDER=" + provider,
					"SPORE_COORDINATOR_ROLE_SHARED=" + shared,
				}
				switch {
				case c.role == "unset":
				case c.relative:
					cmd.Env = append(cmd.Env, "SPORE_COORDINATOR_ROLE="+c.role)
				case c.role == "":
					cmd.Env = append(cmd.Env, "SPORE_COORDINATOR_ROLE="+filepath.Join(root, own))
				default:
					cmd.Env = append(cmd.Env, "SPORE_COORDINATOR_ROLE="+filepath.Join(root, c.role))
				}
				var stderr strings.Builder
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("shim: %v: %s", err, stderr.String())
				}

				out, err := os.ReadFile(argsFile)
				if err != nil {
					t.Fatalf("%s did not start: %v: %s", provider, err, stderr.String())
				}
				args := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
				got := args[len(args)-1]
				if c.want == "" {
					// No prompt: the last argument is a flag or its value.
					for _, a := range args {
						if strings.Contains(a, "# spore coordinator") || strings.Contains(a, "PROJECT") {
							t.Errorf("unexpected prompt %.80q", a)
						}
					}
				} else if got != c.want {
					t.Errorf("prompt = %.80q, want %.80q", got, c.want)
				}
				if c.stderr == "" && strings.Contains(stderr.String(), "role") {
					t.Errorf("unexpected stderr %q", stderr.String())
				}
				if !strings.Contains(stderr.String(), c.stderr) {
					t.Errorf("stderr = %q, want %q", stderr.String(), c.stderr)
				}
			})
		}
	}
}
