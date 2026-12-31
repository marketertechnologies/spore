package secrets

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// git 2.54 has config hooks but no per-event switch, so each hook must
// be off by name. Dropping the event switch from the env shows what
// 2.54 is left with.
func TestHooksOffNamesEveryConfigHook(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	git := func(env []string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git(nil, "init", "-q")
	git(nil, "commit", "-q", "--allow-empty", "-m", "one")
	// "=" would cut a -c argument short, and a dot nests the name.
	for _, name := range []string{"plain", "a=b", "with.dot and space"} {
		git(nil, "config", "hook."+name+".command", "echo ran >> "+marker)
		git(nil, "config", "hook."+name+".event", "reference-transaction")
		git(nil, "config", "hook."+name+".enabled", "true")
	}

	env, err := HooksOff(dir, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(env, func(kv string) bool { return strings.HasSuffix(kv, "=hook.reference-transaction.enabled") })
	if i < 0 {
		t.Fatalf("no event switch in %q", env)
	}
	// Point the event switch at an unused key, keeping the numbering.
	key, _, _ := strings.Cut(env[i], "=")
	env[i] = key + "=spore.unused"
	git(env, "update-ref", "refs/heads/quiet", "HEAD")
	if b, err := os.ReadFile(marker); err == nil {
		t.Fatalf("a config hook ran: %s", b)
	}
	git(nil, "update-ref", "refs/heads/loud", "HEAD")
	if _, err := os.ReadFile(marker); err != nil {
		t.Fatal("the planted hooks never fire, so this test proves nothing")
	}
}
