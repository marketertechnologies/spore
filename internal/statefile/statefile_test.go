package statefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDirRefusesLinks(t *testing.T) {
	base, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"out": elsewhere, "within": "real"} {
		if err := os.Symlink(target, filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
		for _, parts := range [][]string{{name}, {name, "sub"}} {
			if _, err := Make(base, 0o700, parts...); !errors.Is(err, ErrUnsafe) {
				t.Errorf("Make(%q) = %v, want ErrUnsafe", parts, err)
			}
			if _, err := Open(base, parts...); !errors.Is(err, ErrUnsafe) {
				t.Errorf("Open(%q) = %v, want ErrUnsafe", parts, err)
			}
		}
	}
	if left, _ := os.ReadDir(elsewhere); len(left) != 0 {
		t.Errorf("created through a link: %v", left)
	}
	if _, err := Open(base, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(missing) = %v", err)
	}
	// The base may be the operator's own link.
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Make(link, 0o700, "a", "b"); err != nil {
		t.Errorf("Make under a linked base: %v", err)
	}
}

func TestFiles(t *testing.T) {
	base := t.TempDir()
	dir, err := Make(base, 0o700, "d")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	path := func(name string) string { return filepath.Join(base, "d", name) }
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path("link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path("fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link", "fifo"} {
		if _, err := Read(dir, name, 10); !errors.Is(err, ErrUnsafe) {
			t.Errorf("Read(%s) = %v, want ErrUnsafe", name, err)
		}
		if _, err := OpenLock(dir, name); !errors.Is(err, ErrUnsafe) {
			t.Errorf("OpenLock(%s) = %v, want ErrUnsafe", name, err)
		}
		// Write replaces the entry, not what it points to.
		if err := Write(dir, name, []byte("new"), 0o600); err != nil {
			t.Fatalf("Write(%s): %v", name, err)
		}
		if b, err := Read(dir, name, 10); err != nil || string(b) != "new" {
			t.Errorf("after Write(%s): %q, %v", name, b, err)
		}
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("victim = %q", b)
	}
	if _, err := Read(dir, "fifo", 2); !errors.Is(err, ErrUnsafe) {
		t.Errorf("oversize = %v, want ErrUnsafe", err)
	}
	if _, err := Read(dir, "none", 2); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing = %v", err)
	}
	lock, err := OpenLock(dir, "lock")
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	if left, _ := os.ReadDir(filepath.Join(base, "d")); len(left) != 3 {
		t.Errorf("temp files left behind: %v", left)
	}
}
