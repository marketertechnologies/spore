package task

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestTellWritesJSON(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)

	if err := Tell("foo", "hello"); err != nil {
		t.Fatalf("Tell: %v", err)
	}

	inbox := filepath.Join(state, "spore", filepath.Base(dir), "foo", "inbox")
	entries := inboxMessages(t, inbox)
	if len(entries) != 1 {
		t.Fatalf("inbox messages = %v, want 1", entries)
	}
	name := entries[0]

	raw, err := os.ReadFile(filepath.Join(inbox, name))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Slug string `json:"slug"`
		TS   string `json:"ts"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Slug != "foo" {
		t.Errorf("slug = %q, want foo", got.Slug)
	}
	if got.Msg != "hello" {
		t.Errorf("msg = %q, want hello", got.Msg)
	}
	if got.TS == "" {
		t.Error("ts is empty")
	}
}

func TestWriteUniqueInboxFilePreservesCollisions(t *testing.T) {
	dir := t.TempDir()
	body1 := []byte(`{"msg":"first"}`)
	body2 := []byte(`{"msg":"second"}`)

	if _, err := writeUniqueInboxFile(dir, 1234, body1); err != nil {
		t.Fatalf("first writeUniqueInboxFile: %v", err)
	}
	if _, err := writeUniqueInboxFile(dir, 1234, body2); err != nil {
		t.Fatalf("second writeUniqueInboxFile: %v", err)
	}

	first, err := os.ReadFile(filepath.Join(dir, "1234.json"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(filepath.Join(dir, "1234-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(body1) {
		t.Errorf("first body = %s, want %s", first, body1)
	}
	if string(second) != string(body2) {
		t.Errorf("second body = %s, want %s", second, body2)
	}
}

func TestTellCoordinatorWritesCoordinatorInbox(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", "")

	if err := Tell("coordinator", "ready abc123"); err != nil {
		t.Fatalf("Tell: %v", err)
	}

	want, err := CoordinatorInboxDirForProject("")
	if err != nil {
		t.Fatal(err)
	}
	if want != filepath.Join(state, "spore", "coordinator", filepath.Base(dir), "inbox") {
		t.Fatalf("CoordinatorInboxDirForProject = %q", want)
	}
	if entries := inboxMessages(t, want); len(entries) != 1 {
		t.Fatalf("coordinator inbox messages = %v, want 1", entries)
	}
	if _, err := os.Stat(filepath.Join(state, "spore", filepath.Base(dir), "coordinator")); !os.IsNotExist(err) {
		t.Errorf("Tell wrote the legacy per-project coordinator dir (stat err %v)", err)
	}
}

func inboxMessages(t *testing.T, inbox string) []string {
	t.Helper()
	entries, err := os.ReadDir(inbox)
	if err != nil {
		t.Fatalf("read inbox: %v", err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestWriteUniqueInboxFileLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	if _, err := writeUniqueInboxFile(dir, 1, []byte(`{"msg":"x"}`)); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(filepath.Join(dir, ".tmp"))
	if err != nil || len(left) != 0 {
		t.Fatalf(".tmp = %v (err %v), want empty", left, err)
	}
}

func TestWriteUniqueInboxFileFallsBackWithoutHardLinks(t *testing.T) {
	linkFile = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	t.Cleanup(func() { linkFile = os.Link })
	dir := t.TempDir()
	for _, m := range []string{"first", "second"} {
		if _, err := writeUniqueInboxFile(dir, 7, []byte(`{"msg":"`+m+`"}`)); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
	for name, want := range map[string]string{"7.json": "first", "7-1.json": "second"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !strings.Contains(string(got), want) {
			t.Errorf("%s = %q (err %v), want %s", name, got, err, want)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(dir, ".tmp")); len(left) != 0 {
		t.Errorf(".tmp not empty: %v", left)
	}
}
