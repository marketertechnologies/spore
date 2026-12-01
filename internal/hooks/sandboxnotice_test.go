package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/task"
)

func sandboxProject(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return root
}

func eventKinds(t *testing.T, project string) []string {
	t.Helper()
	p, err := events.Path(project)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	var kinds []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			kinds = append(kinds, l)
		}
	}
	return kinds
}

func TestNoticeSandboxRequestOnce(t *testing.T) {
	env := setupAlerts(t, "proj")
	root := sandboxProject(t)
	n := SandboxNotice{ID: "sr-1", Project: "proj", Change: "allow-domain pkg.example.com", Reason: "needs #(rm -rf)\nthe gem", Requester: "task-1", Status: "pending"}
	for i := 0; i < 3; i++ {
		if err := NoticeSandboxRequest(root, n); err != nil {
			t.Fatal(err)
		}
	}
	if len(*env.shown) != 1 || !strings.Contains((*env.shown)[0], "sr-1") || !strings.Contains((*env.shown)[0], "sudo spore sandbox approve sr-1") {
		t.Fatalf("operator display = %q", *env.shown)
	}
	if strings.Contains((*env.shown)[0], "\n") {
		t.Fatalf("display spans lines: %q", (*env.shown)[0])
	}
	notices := coordinatorNotices(t, env.coordState, "proj")
	if len(notices) != 1 || !strings.HasPrefix(notices[0], SandboxRequestSource+": ") || !strings.Contains(notices[0], "operator's alone") {
		t.Fatalf("coordinator notices = %q", notices)
	}
	if k := eventKinds(t, "proj"); len(k) != 1 || !strings.Contains(k[0], events.SandboxRequest) || strings.Contains(k[0], "rm -rf") {
		t.Fatalf("events = %q", k)
	}
	ForgetSandboxNotices("proj", map[string]bool{"sr-1": true})
	if err := NoticeSandboxRequest(root, n); err != nil || len(*env.shown) != 1 {
		t.Fatalf("a live request re-announced: %v %q", err, *env.shown)
	}
	ForgetSandboxNotices("proj", nil)
	if err := NoticeSandboxRequest(root, n); err != nil || len(*env.shown) != 2 {
		t.Fatalf("a forgotten claim must announce again: %v %q", err, *env.shown)
	}
}

func TestNoticeSandboxDecisionTellsRequesterAndCoordinator(t *testing.T) {
	env := setupAlerts(t, "proj")
	root := sandboxProject(t)
	state, err := task.StateDirForProject(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "task-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(7 * 24 * time.Hour)
	n := SandboxNotice{ID: "sr-1", Project: "proj", Change: "allow-domain pkg.example.com", Requester: "task-1", Status: "approved", DecidedBy: "alice", ExpiresAt: exp}
	for i := 0; i < 2; i++ {
		if err := NoticeSandboxDecision(root, n); err != nil {
			t.Fatal(err)
		}
	}
	notices := coordinatorNotices(t, env.coordState, "proj")
	if len(notices) != 1 || !strings.HasPrefix(notices[0], SandboxDecisionSource+": ") || !strings.Contains(notices[0], "approved by alice") {
		t.Fatalf("coordinator notices = %q", notices)
	}
	inbox, _ := task.InboxDirForProject(root, "task-1")
	msgs := pendingJSON(t, inbox)
	if len(msgs) != 1 {
		t.Fatalf("requester inbox has %d messages", len(msgs))
	}
	if b, _ := os.ReadFile(msgs[0]); !strings.Contains(string(b), "next pane launch") {
		t.Fatalf("requester message = %s", b)
	}

	deny := SandboxNotice{ID: "sr-2", Project: "proj", Change: "allow-domain x.example.com", Requester: "gone-task", Status: "denied", DecidedBy: "alice", DecisionReason: "use the mirror"}
	if err := NoticeSandboxDecision(root, deny); err != nil {
		t.Fatal(err)
	}
	if got := coordinatorNotices(t, env.coordState, "proj"); len(got) != 2 || !strings.Contains(got[1], "use the mirror") {
		t.Fatalf("denial notices = %q", got)
	}
	if _, err := os.Stat(filepath.Join(state, "gone-task")); err == nil {
		t.Fatal("a finished task's inbox was created")
	}
}
