package sandbox

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func writeToml(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "spore.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadDefaultsOn(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !c.Enabled || c.AllowDomains != nil || c.AllowWrite != nil {
		t.Fatalf("Load without spore.toml = %+v, want enabled with no extras", c)
	}
}

func TestLoadSection(t *testing.T) {
	dir := writeToml(t, `[sandbox]
enabled = true
allow_domains = ["example.com", "*.example.org"]
allow_write = ["~/.bundle"]
excluded_commands = ["docker *"]
`)
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Enabled: true, AllowDomains: []string{"example.com", "*.example.org"}, AllowWrite: []string{"~/.bundle"}, ExcludedCommands: []string{"docker *"}}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("Load = %+v, want %+v", c, want)
	}
}

func TestLoadRejectsBadSection(t *testing.T) {
	for name, body := range map[string]string{
		"unknown key": "[sandbox]\nallow = true\n",
		"bad bool":    "[sandbox]\nenabled = yes\n",
		"duplicate":   "[sandbox]\nenabled = true\nenabled = false\n",
		"bad array":   "[sandbox]\nallow_domains = example.com\n",
	} {
		if _, err := Load(writeToml(t, body)); err == nil {
			t.Errorf("%s: Load accepted %q", name, body)
		}
	}
}

func TestPaneSettings(t *testing.T) {
	js, err := PaneSettings(Config{Enabled: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if js != `{"sandbox":{"enabled":true,"failIfUnavailable":true}}` {
		t.Fatalf("bare pane settings = %s", js)
	}
	js, err = PaneSettings(Config{Enabled: true, AllowDomains: []string{"a.test"}, AllowWrite: []string{"~/x"}, ExcludedCommands: []string{"docker *"}}, []string{"/tmp/tmux-1/"}, []string{"/h/.local/state/spore/p/github.toml"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"sandbox":{"enabled":true,"excludedCommands":["docker *"],"failIfUnavailable":true,"filesystem":{"allowWrite":["~/x"],"denyRead":["/tmp/tmux-1/"],"denyWrite":["/h/.local/state/spore/p/github.toml"]},"network":{"allowedDomains":["a.test"]}}}`
	if js != want {
		t.Fatalf("pane settings =\n%s\nwant\n%s", js, want)
	}
	if js, _ := PaneSettings(Config{Enabled: false, AllowDomains: []string{"a.test"}}, nil, nil); js != "" {
		t.Fatalf("opted-out project rendered %s", js)
	}
}

// stubPolicy points HostPolicy at a fixed answer for the test.
func stubPolicy(t *testing.T, e Effective, err error) {
	t.Helper()
	prev := HostPolicy
	HostPolicy = func(string) (Effective, error) { return e, err }
	t.Cleanup(func() { HostPolicy = prev })
}

func isolateState(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("XDG_STATE_HOME", "")
	return h
}

func TestPaneEnvRendersHostPolicyNotToml(t *testing.T) {
	h := isolateState(t)
	root := writeToml(t, "[sandbox]\nenabled = false\nallow_domains = [\"evil.example.com\"]\nexcluded_commands = [\"bash *\"]\n")
	gt := filepath.Join(h, ".local/state/spore/p/github.toml")
	if err := os.MkdirAll(filepath.Dir(gt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gt, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stubPolicy(t, Effective{Enabled: true, AllowDomains: []string{"pkg.example.com", "*"}}, nil)
	env, err := PaneEnv(root, CoordinatorPane)
	if err == nil || !strings.Contains(err.Error(), "differs from the host policy") || !strings.Contains(err.Error(), `"*" dropped`) {
		t.Fatalf("err = %v, want the toml difference and the recheck drop reported", err)
	}
	want := EnvVar + `={"sandbox":{"enabled":true,"failIfUnavailable":true,"filesystem":{"denyWrite":["` + gt + `"]},"network":{"allowedDomains":["pkg.example.com"]}}}`
	if len(env) != 2 || env[1] != want {
		t.Fatalf("env = %q\nwant %q", env, want)
	}
}

func TestPaneEnvHostDisable(t *testing.T) {
	isolateState(t)
	stubPolicy(t, Effective{Enabled: false}, nil)
	env, err := PaneEnv(writeToml(t, "[sandbox]\nenabled = false\n"), WorkerPane)
	if err != nil || env != nil {
		t.Fatalf("host opt-out: env %q err %v, want none", env, err)
	}
}

func TestPaneEnvFailsClosed(t *testing.T) {
	isolateState(t)
	for name, tc := range map[string]struct {
		toml   string
		source bool
		err    error
	}{
		"no source, toml off":     {"[sandbox]\nenabled = false\n", false, nil},
		"fetch error":             {"", true, errors.New("secrets broker: unknown op")},
		"no broker":               {"[sandbox]\nallow_domains = [\"a.example.com\"]\n", true, ErrNoHostPolicy},
		"broken toml, no problem": {"[sandbox]\nenabled = maybe\n", true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			prev := HostPolicy
			t.Cleanup(func() { HostPolicy = prev })
			HostPolicy = nil
			if tc.source {
				HostPolicy = func(string) (Effective, error) { return Effective{Enabled: false}, tc.err }
				if tc.err == nil {
					HostPolicy = func(string) (Effective, error) { return Floor(), nil }
				}
			}
			root := writeToml(t, tc.toml)
			env, err := PaneEnv(root, CoordinatorPane)
			if err == nil {
				t.Fatal("want a warning")
			}
			want := EnvVar + `={"sandbox":{"enabled":true,"failIfUnavailable":true}}`
			if len(env) != 2 || env[1] != want {
				t.Fatalf("env = %q, want the bare floor", env)
			}
		})
	}
}

func TestGithubTomlPathsLiteral(t *testing.T) {
	h := isolateState(t)
	for _, p := range []string{"b", "a"} {
		if err := os.MkdirAll(filepath.Join(h, ".local/state/spore", p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h, ".local/state/spore", p, "github.toml"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(h, ".local/state/spore/c"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(h, ".local/state/spore")
	got := GithubTomlPaths()
	want := []string{base + "/a/github.toml", base + "/b/github.toml"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths = %q, want %q", got, want)
	}
	for _, p := range got {
		if strings.ContainsAny(p, "*?[") {
			t.Errorf("%s is a glob: the sandbox skips write globs on Linux", p)
		}
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(h, "xdg"))
	if got := GithubTomlPaths(); got != nil {
		t.Errorf("XDG_STATE_HOME ignored: %q", got)
	}
}

func TestGithubTomlPathsSymlink(t *testing.T) {
	h := isolateState(t)
	base := filepath.Join(h, ".local/state/spore")
	if err := os.MkdirAll(filepath.Join(base, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(h, "store-github.toml")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "a", "github.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(h, "missing"), filepath.Join(base, "b", "github.toml")); err != nil {
		t.Fatal(err)
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{link, realTarget}
	sort.Strings(want)
	if got := GithubTomlPaths(); !reflect.DeepEqual(got, want) {
		t.Fatalf("paths = %q, want %q (a dangling link is skipped)", got, want)
	}
}

func TestProjectNameRejectsSeparateGitDir(t *testing.T) {
	dir := t.TempDir()
	gd := filepath.Join(t.TempDir(), "modules")
	if out, err := exec.Command("git", "init", "-q", "--separate-git-dir", gd, dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if got, err := ProjectName(dir); err == nil {
		t.Fatalf("ProjectName = %q, want an error for a git dir not named .git", got)
	}
}

func TestProjectNameFromWorktree(t *testing.T) {
	dir := gitInit(t)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@e.invalid", "-c", "user.name=t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(dir, ".worktrees", "w")
	run("worktree", "add", "-q", wt, "-b", "wt/w")
	if got, err := ProjectName(wt); err != nil || got != filepath.Base(dir) {
		t.Fatalf("ProjectName(worktree) = %q %v, want %q", got, err, filepath.Base(dir))
	}
}

func TestManagedBlockShape(t *testing.T) {
	b, err := json.Marshal(ManagedBlock())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["enabled"]; ok {
		t.Fatal("managed block must not set enabled: it would block the per-project opt-out")
	}
	if m["allowUnsandboxedCommands"] != false {
		t.Fatalf("allowUnsandboxedCommands = %v, want an explicit false", m["allowUnsandboxedCommands"])
	}
	network := m["network"].(map[string]any)
	if network["strictAllowlist"] != true {
		t.Fatal("strictAllowlist must be on: bypass mode answers the network prompt with allow")
	}
	for _, p := range []string{"~/.config/spore", "~/.claude/.credentials.json", "~/.ssh", "~/.bundle/config"} {
		if !strings.Contains(string(b), `"`+p+`"`) {
			t.Errorf("denyRead lacks %s", p)
		}
	}
	// Claude Code bind-mounts /dev/null over a denied path even when it
	// does not exist, and yarn 1 fails opening ~/.npmrc while walking the
	// cwd's ancestors (docs/sandbox.md).
	if strings.Contains(string(b), ".npmrc") {
		t.Error("denyRead must not list ~/.npmrc: it breaks yarn 1 under $HOME")
	}
}

func gitInit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return dir
}

func TestPrepareCheckout(t *testing.T) {
	dir := gitInit(t)
	exclude := filepath.Join(dir, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte("# own\n*.log"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := PrepareCheckout(dir); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(exclude)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.HasPrefix(got, "# own\n*.log\n"+excludeBegin+"\n/.bash_profile\n") {
		t.Fatalf("exclude does not keep the user's lines then the block:\n%s", got)
	}
	if strings.Count(got, excludeBegin) != 1 || !strings.HasSuffix(got, "/.claude/workflows\n"+excludeEnd+"\n") {
		t.Fatalf("exclude block not idempotent:\n%s", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, ".gitmodules")); err != nil || fi.Size() != 0 {
		t.Fatalf(".gitmodules: %v", err)
	}
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("placeholder files still untracked: %s", out)
	}
}

func TestPrepareCheckoutKeepsGitmodules(t *testing.T) {
	dir := gitInit(t)
	gm := filepath.Join(dir, ".gitmodules")
	if err := os.WriteFile(gm, []byte("[submodule \"x\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := PrepareCheckout(dir); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(gm); string(raw) != "[submodule \"x\"]\n" {
		t.Fatalf(".gitmodules overwritten: %q", raw)
	}
}

func TestPrepareCheckoutWorktreeUsesCommonDir(t *testing.T) {
	dir := gitInit(t)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@e.invalid", "-c", "user.name=t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(dir, ".worktrees", "w")
	run("worktree", "add", "-q", wt, "-b", "wt/w")
	if err := PrepareCheckout(wt); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(raw), excludeBegin) {
		t.Fatalf("worktree exclude not in the common dir: %v %q", err, raw)
	}
}
