package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/versality/spore/internal/fleet"
)

func TestIsCoordinatorSession(t *testing.T) {
	state := t.TempDir()
	cases := []struct {
		name     string
		envInbox string
		envState string
		envCoord string
		want     bool
	}{
		{"empty inbox is not coordinator", "", state, "", false},
		{"inbox exactly the legacy state dir", state, state, "", true},
		{"inbox under legacy state dir", filepath.Join(state, "proj/inbox"), state, "", true},
		{"inbox under kernel-neutral state dir", filepath.Join(state, "proj/inbox"), "", state, true},
		{"inbox unrelated to state dirs", "/tmp/rower-x/inbox", state, state, false},
		{"trailing slash on state dir is normalised", filepath.Join(state, "proj/inbox"), state + "/", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SPORE_TASK_INBOX", tc.envInbox)
			t.Setenv("SKYHELM_STATE_DIR", tc.envState)
			t.Setenv("SPORE_COORDINATOR_STATE_DIR", tc.envCoord)
			if got := isCoordinatorSession(); got != tc.want {
				t.Errorf("isCoordinatorSession() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveMaxWorkers_HonoursWTFleetFloor(t *testing.T) {
	t.Setenv("SPORE_FLEET_MAX_WORKERS", "")
	t.Setenv("WT_FLEET_FLOOR", "8")
	root := t.TempDir()
	got, err := resolveMaxWorkers(0, root)
	if err != nil {
		t.Fatalf("resolveMaxWorkers: %v", err)
	}
	if got != 8 {
		t.Errorf("got %d, want 8 (from WT_FLEET_FLOOR)", got)
	}
}

func TestResolveMaxWorkers_SporeMaxBeatsWTFloor(t *testing.T) {
	t.Setenv("SPORE_FLEET_MAX_WORKERS", "4")
	t.Setenv("WT_FLEET_FLOOR", "8")
	root := t.TempDir()
	got, err := resolveMaxWorkers(0, root)
	if err != nil {
		t.Fatalf("resolveMaxWorkers: %v", err)
	}
	if got != 4 {
		t.Errorf("got %d, want 4 (SPORE_FLEET_MAX_WORKERS wins)", got)
	}
}

func TestResolveMaxWorkers_BadWTFloorErrors(t *testing.T) {
	t.Setenv("SPORE_FLEET_MAX_WORKERS", "")
	t.Setenv("WT_FLEET_FLOOR", "0")
	root := t.TempDir()
	if _, err := resolveMaxWorkers(0, root); err == nil {
		t.Error("expected error for WT_FLEET_FLOOR=0")
	}
}

// runMatterSync was the prior CLI-level wrapper around the Linear
// adapter. The matter sync now runs inside fleet.Reconcile (see
// internal/fleet/matter_test.go) and the Linear adapter has its own
// integration suite (internal/matter/linear/linear_test.go), so the
// CLI no longer owns its own coverage of the matter pass.

func TestFleetReplenishHook_StdoutEmpty(t *testing.T) {
	state := t.TempDir()
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", state)
	t.Setenv("SKYHELM_STATE_DIR", "")
	t.Setenv("SPORE_TASK_INBOX", filepath.Join(state, "inbox"))
	t.Setenv("AGENT_BUDGET_STATE_DIR", t.TempDir())
	t.Setenv("AGENT_BUDGET_MODE", "api")
	t.Setenv("SPORE_FLEET_MAX_WORKERS", "2")
	t.Chdir(initGitRepo(t))

	orig := replenishReconcile
	t.Cleanup(func() { replenishReconcile = orig })
	replenishReconcile = func(fleet.Config) (fleet.Result, error) {
		return fleet.Result{Active: []string{"a"}, Spawned: []string{"a"}}, nil
	}

	code, stdout, stderr := captureHook(t, `{"hook_event_name":"Stop"}`, func() int {
		if err := runFleetReplenishHook(nil); err != nil {
			t.Errorf("runFleetReplenishHook: %v", err)
			return 1
		}
		return 0
	})
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty (codex parses it as JSON)", stdout)
	}
	if !strings.Contains(stderr, "replenish-hook: active=1 spawned=1") {
		t.Errorf("stderr = %q, want status line", stderr)
	}
}

func TestFleetWorkerAgentSetPrintClear(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	t.Setenv("SPORE_PROJECT_ROOT", root)

	if err := runFleet([]string{"worker-agent", "gemini"}); err == nil {
		t.Error("unknown agent accepted")
	}
	if err := runFleet([]string{"worker-agent", "codex"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	if a, src, err := fleet.EffectiveWorkerDefault(root); err != nil || a != "codex" || src != fleet.WorkerDefaultFromOverlay {
		t.Errorf("after set = %q %q %v, want codex from overlay", a, src, err)
	}
	if err := runFleet([]string{"worker-agent"}); err != nil {
		t.Fatalf("print: %v", err)
	}
	if err := runFleet([]string{"worker-agent", "--clear"}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if a, src, _ := fleet.EffectiveWorkerDefault(root); a != "claude" || src != fleet.WorkerDefaultFromKernel {
		t.Errorf("after clear = %q %q, want kernel claude", a, src)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("project root not untouched: %v", entries)
	}
}

func initGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init")
	return dir
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func TestFleetReplenishHook_SkipsNonProjectRoot(t *testing.T) {
	repo := initGitRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, repo, "worktree", "add", "-q", wt)

	cases := []struct {
		name, dir string
		want      bool
	}{
		{"repo root", repo, true},
		{"not a repo", t.TempDir(), false},
		{"subdir", sub, false},
		{"linked worktree", wt, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("SPORE_COORDINATOR_STATE_DIR", state)
			t.Setenv("SKYHELM_STATE_DIR", "")
			t.Setenv("SPORE_TASK_INBOX", filepath.Join(state, "inbox"))
			t.Setenv("AGENT_BUDGET_STATE_DIR", t.TempDir())
			t.Setenv("AGENT_BUDGET_MODE", "api")
			t.Setenv("SPORE_FLEET_MAX_WORKERS", "2")
			t.Chdir(tc.dir)

			called := false
			orig := replenishReconcile
			t.Cleanup(func() { replenishReconcile = orig })
			replenishReconcile = func(fleet.Config) (fleet.Result, error) {
				called = true
				return fleet.Result{}, nil
			}
			code, stdout, _ := captureHook(t, `{"hook_event_name":"Stop"}`, func() int {
				if err := runFleetReplenishHook(nil); err != nil {
					t.Errorf("runFleetReplenishHook: %v", err)
					return 1
				}
				return 0
			})
			if code != 0 || stdout != "" {
				t.Errorf("code=%d stdout=%q, want 0 and empty", code, stdout)
			}
			if called != tc.want {
				t.Errorf("reconcile called = %v, want %v", called, tc.want)
			}
		})
	}
}
