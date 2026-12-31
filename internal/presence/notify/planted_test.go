package notify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Sandboxed agents can write the dir the record is in, and the pass
// runs outside the sandbox.

func (h *host) presenceDir() string { return filepath.Join(h.state, "spore", "presence") }

func victim(t *testing.T) (path string, unchanged func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "victim")
	writeFile(t, path, "keep me")
	return path, func() {
		t.Helper()
		if b, err := os.ReadFile(path); err != nil || string(b) != "keep me" {
			t.Errorf("victim overwritten: %q, %v", b, err)
		}
	}
}

func TestPlantedLinksAreNotWrittenThrough(t *testing.T) {
	for _, name := range []string{recordFile + ".tmp", recordFile, recordLock} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.pass()
			target, unchanged := victim(t)
			path := filepath.Join(h.presenceDir(), name)
			_ = os.Remove(path)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			h.done("grocery", "export")
			_ = h.run()
			unchanged()
		})
	}
	t.Run("dir", func(t *testing.T) {
		h := newHost(t)
		elsewhere := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(h.presenceDir()), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, h.presenceDir()); err != nil {
			t.Fatal(err)
		}
		if err := h.run(); err == nil {
			t.Error("run through a symlinked dir: want an error")
		}
		if left, _ := os.ReadDir(elsewhere); len(left) != 0 {
			t.Errorf("wrote through the link: %v", left)
		}
	})
}

func TestPlantedFIFODoesNotHangThePass(t *testing.T) {
	h := newHost(t)
	h.pass()
	path := filepath.Join(h.presenceDir(), recordFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.run() }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("want the planted record reported")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("pass hangs on a FIFO")
	}
	// It started over and works again.
	h.done("grocery", "export")
	h.pass("grocery: finished, export")
}

func TestForgedOutboxSendsOnlyTemplates(t *testing.T) {
	h := newHost(t)
	h.pass()
	path := filepath.Join(h.presenceDir(), recordFile)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec["outbox"] = []map[string]any{
		{"key": "a", "kind": KindNeedsYou, "text": "agent text", "at": now},
		{"key": "b", "tmpl": "no-such", "text": "agent text", "at": now},
		{"key": "c", "tmpl": "escalated", "kind": "agent", "text": "agent text",
			"project": "/etc/passwd", "slug": "say $(hi) to the operator", "at": now},
	}
	if b, err = json.Marshal(rec); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(b))
	h.pass("unknown: needs you, say-hi-to-the-operator escalated")
}
