package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestExitSelf(t *testing.T) {
	cases := []struct {
		name     string
		self     string
		wantKill string
		wantErr  error
	}{
		{"worker", "spore/proj/task-a", "spore/proj/task-a", nil},
		{"role pane", "spore-role/proj/task-a/engineer", "spore-role/proj/task-a/engineer", nil},
		{"not in tmux", "", "", ErrNotInSession},
		{"coordinator", "spore/proj/coordinator", "", ErrCoordinatorSession},
		{"bare coordinator", "coordinator", "", ErrCoordinatorSession},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prevSelf, prevKill, prevOwn := stopSelf, stopKill, exitPaneOwned
			t.Cleanup(func() { stopSelf, stopKill, exitPaneOwned = prevSelf, prevKill, prevOwn })
			exitPaneOwned = func(string) bool { return true }
			stopSelf = func() string { return c.self }
			killed := ""
			stopKill = func(name string) error { killed = name; return nil }
			_, err := ExitSelf()
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			if killed != c.wantKill {
				t.Fatalf("killed %q, want %q", killed, c.wantKill)
			}
		})
	}
}

func TestExitSelfRefusesAnotherPane(t *testing.T) {
	prevSelf, prevKill, prevOwn := stopSelf, stopKill, exitPaneOwned
	t.Cleanup(func() { stopSelf, stopKill, exitPaneOwned = prevSelf, prevKill, prevOwn })
	stopSelf = func() string { return "spore/proj/other" }
	killed := false
	stopKill = func(string) error { killed = true; return nil }
	exitPaneOwned = func(string) bool { return false }
	if _, err := ExitSelf(); !errors.Is(err, ErrNotOwnPane) || killed {
		t.Fatalf("err = %v killed = %v, want ErrNotOwnPane and no kill", err, killed)
	}
}

func TestPaneIsAncestorRefusesUnknownPane(t *testing.T) {
	shimDir := t.TempDir()
	// A tmux shim that reports this process's parent as the pane's
	// process, and another pane's pid for %9.
	script := "#!/bin/sh\nfor a; do last=$a; done\ncase \"$last\" in *pane_pid*) if [ \"$PANE\" = own ]; then echo " + strconv.Itoa(os.Getppid()) + "; else echo 1; fi;; esac\n"
	if err := os.WriteFile(filepath.Join(shimDir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+":"+os.Getenv("PATH"))
	t.Setenv("PANE", "own")
	if !paneIsAncestor("%1") {
		t.Error("a pane whose process is this process's parent must count as owned")
	}
	t.Setenv("PANE", "other")
	if paneIsAncestor("%9") {
		t.Error("a pane with an unrelated pid must not count as owned")
	}
}
