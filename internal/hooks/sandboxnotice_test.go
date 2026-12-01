package hooks

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

func TestTellTaskIfLiveRefusesPathSlugs(t *testing.T) {
	setupAlerts(t, "proj")
	root := sandboxProject(t)
	state, _ := task.StateDirForProject(root)
	if err := os.MkdirAll(filepath.Join(state, "inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"..", ".", "../..", "a/b", `a\b`, ""} {
		if err := tellTaskIfLive(root, slug, "x"); err != nil {
			t.Fatalf("%q: %v", slug, err)
		}
	}
	var stray []string
	_ = filepath.WalkDir(filepath.Dir(state), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".json") {
			stray = append(stray, p)
		}
		return nil
	})
	if len(stray) != 0 {
		t.Fatalf("messages written for path-like slugs: %v", stray)
	}
}

func TestClipKeepsRunesWhole(t *testing.T) {
	got := clip(strings.Repeat("å", 10), 5)
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
		t.Fatalf("clip = %q", got)
	}
	if got := clip("short", 10); got != "short" {
		t.Fatalf("clip short = %q", got)
	}
}

func TestNoticeSandboxRequestRetriesAfterAFailedSend(t *testing.T) {
	env := setupAlerts(t, "proj")
	root := sandboxProject(t)
	n := SandboxNotice{ID: "sr-1", Project: "proj", Change: "allow-domain pkg.example.com", Reason: "r", Requester: "task-1", Status: "pending"}
	displayToOperator = func(string) error { return errors.New("tmux down") }
	if err := NoticeSandboxRequest(root, n); err == nil {
		t.Fatal("failed send reported no error")
	}
	if k := eventKinds(t, "proj"); len(k) != 0 {
		t.Fatalf("event recorded for an unsent notice: %q", k)
	}
	displayToOperator = func(msg string) error { *env.shown = append(*env.shown, msg); return nil }
	if err := NoticeSandboxRequest(root, n); err != nil || len(*env.shown) != 1 {
		t.Fatalf("retry: %v %q", err, *env.shown)
	}
}

func TestNoticeSandboxDecisionTellsEveryRequester(t *testing.T) {
	env := setupAlerts(t, "proj")
	root := sandboxProject(t)
	state, _ := task.StateDirForProject(root)
	for _, slug := range []string{"task-1", "task-2"} {
		if err := os.MkdirAll(filepath.Join(state, slug), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	n := SandboxNotice{ID: "sr-1", Project: "proj", Change: "allow-domain x.example.com", Requester: "task-1", Also: []string{"task-2"}, Status: "expired", DecidedBy: "broker"}
	if err := NoticeSandboxDecision(root, n); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"task-1", "task-2"} {
		inbox, _ := task.InboxDirForProject(root, slug)
		msgs := pendingJSON(t, inbox)
		if len(msgs) != 1 {
			t.Fatalf("%s inbox has %d messages", slug, len(msgs))
		}
		if b, _ := os.ReadFile(msgs[0]); !strings.Contains(string(b), "expired undecided") {
			t.Fatalf("%s message = %s", slug, b)
		}
	}
	if got := coordinatorNotices(t, env.coordState, "proj"); len(got) != 1 {
		t.Fatalf("coordinator notices = %q", got)
	}
}
