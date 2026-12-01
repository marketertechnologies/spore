package fleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/versality/spore/internal/secrets"
)

func TestNoticeSandboxRequestsAnnouncesEachOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	coord := t.TempDir()
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", coord)
	// The operator display shells out to tmux: a stub keeps the test
	// off any live server.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	now := time.Now()
	decided := now.Add(-time.Minute)
	stale := now.Add(-48 * time.Hour)
	reqs := []secrets.SandboxRequest{
		{ID: "sr-p", Project: "proj", Kind: "allow-domain", Value: "p.example.com", Reason: "r", Status: secrets.StatusPending},
		{ID: "sr-d", Project: "proj", Kind: "allow-domain", Value: "d.example.com", Reason: "r", Status: secrets.StatusDenied, DecidedBy: "alice", DecidedAt: &decided},
		{ID: "sr-old", Project: "proj", Kind: "allow-domain", Value: "o.example.com", Reason: "r", Status: secrets.StatusApproved, DecidedBy: "alice", DecidedAt: &stale},
	}
	prev := sandboxRequestsFor
	sandboxRequestsFor = func(string) ([]secrets.SandboxRequest, bool) { return reqs, true }
	t.Cleanup(func() { sandboxRequestsFor = prev })

	for i := 0; i < 3; i++ {
		noticeSandboxRequests(root, now)
	}
	inbox, _ := filepath.Glob(filepath.Join(coord, "proj", "inbox", "*.json"))
	if len(inbox) != 2 {
		t.Fatalf("coordinator inbox has %d notices, want 2 (one request, one fresh decision): %v", len(inbox), inbox)
	}

	sandboxRequestsFor = func(string) ([]secrets.SandboxRequest, bool) { return nil, false }
	noticeSandboxRequests(root, now)
	if again, _ := filepath.Glob(filepath.Join(coord, "proj", "inbox", "*.json")); len(again) != 2 {
		t.Fatalf("no broker changed the inbox: %v", again)
	}
}
