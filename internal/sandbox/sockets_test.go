package sandbox

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestControlSockets(t *testing.T) {
	tmp := t.TempDir()
	mk := func(rel string, dir bool) string {
		p := filepath.Join(tmp, rel)
		if dir {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			return p
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	def := mk("tmux-1000", true)
	custom := mk("custom/tmux-1000", true)
	bare := mk("bare.sock", false)
	bus := mk("run/bus", false)
	agent := mk("agent/ssh.sock", false)
	mk("run/other", false)
	run := filepath.Join(tmp, "run")
	fixed := []string{"$RUN/bus", "$RUN/docker.sock", filepath.Join(tmp, "nope.sock")}
	cases := map[string]struct {
		env  map[string]string
		want []string
	}{
		"default dir and the user bus": {
			map[string]string{"XDG_RUNTIME_DIR": run},
			[]string{bus, def},
		},
		"TMUX_TMPDIR": {
			map[string]string{"XDG_RUNTIME_DIR": run, "TMUX_TMPDIR": filepath.Join(tmp, "custom")},
			[]string{bus, custom, def},
		},
		"-S socket in a tmux-* dir": {
			map[string]string{"XDG_RUNTIME_DIR": run, "TMUX": filepath.Join(custom, "default") + ",12,3"},
			[]string{bus, custom, def},
		},
		"-S socket elsewhere is masked as a file, not its parent dir": {
			map[string]string{"XDG_RUNTIME_DIR": run, "TMUX": bare + ",12,3"},
			[]string{bare, bus, def},
		},
		"SSH_AUTH_SOCK is masked, a relative one is not": {
			map[string]string{"XDG_RUNTIME_DIR": run, "SSH_AUTH_SOCK": agent},
			[]string{agent, bus, def},
		},
		"relative TMUX is ignored": {
			map[string]string{"XDG_RUNTIME_DIR": run, "TMUX": "default,1,0"},
			[]string{bus, def},
		},
	}
	for name, c := range cases {
		env := c.env
		got := controlSockets(1000, tmp, func(k string) string { return env[k] }, fixed)
		want := append([]string(nil), c.want...)
		sort.Strings(want)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestPaneEnvMasksSocketsForWorkersOnly(t *testing.T) {
	isolateState(t)
	stubPolicy(t, Effective{Enabled: true}, nil)
	prev := paneSockets
	paneSockets = func() []string { return []string{"/tmp/tmux-1000"} }
	t.Cleanup(func() { paneSockets = prev })
	root := writeToml(t, "")

	env, err := PaneEnv(root, WorkerPane)
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 2 || !strings.Contains(env[1], `"filesystem":{"denyRead":["/tmp/tmux-1000"]}`) {
		t.Fatalf("worker pane env = %q, want the tmux dir in denyRead", env)
	}
	env, err = PaneEnv(root, CoordinatorPane)
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 2 || strings.Contains(env[1], "denyRead") {
		t.Fatalf("coordinator pane env = %q, want no denyRead", env)
	}
}

func TestRefreshShellRendersCoordinatorKind(t *testing.T) {
	if got := RefreshShell("/p"); !strings.Contains(got, "pane-settings --coordinator --project '/p'") {
		t.Fatalf("RefreshShell = %q, want the --coordinator flag", got)
	}
}

func TestEnsureDir(t *testing.T) {
	tmp := t.TempDir()
	if p := ensureDir(filepath.Join(tmp, "tmux-1000")); p != "" {
		t.Fatalf("problem for a fresh directory: %s", p)
	}
	fi, err := os.Stat(filepath.Join(tmp, "tmux-1000"))
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("stat = %v, %v; want a 0700 directory", fi, err)
	}
	if p := ensureDir(filepath.Join(tmp, "missing", "tmux-1000")); p != "" {
		t.Fatalf("a missing parent is not a problem, got %s", p)
	}
	if _, err := os.Stat(filepath.Join(tmp, "missing")); err == nil {
		t.Fatal("ensureDir created a missing parent")
	}
}

func TestEnsureDirReportsWrongObject(t *testing.T) {
	tmp := t.TempDir()
	file := filepath.Join(tmp, "tmux-1000")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if p := ensureDir(file); !strings.Contains(p, "not a directory") {
		t.Errorf("regular file: problem = %q", p)
	}
	link := filepath.Join(tmp, "elsewhere", "tmux-1000")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmp, link); err != nil {
		t.Fatal(err)
	}
	if p := ensureDir(link); !strings.Contains(p, "not a directory") {
		t.Errorf("symlink: problem = %q", p)
	}
}
