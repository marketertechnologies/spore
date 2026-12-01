package fleet

import (
	"errors"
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
			prevSelf, prevKill := stopSelf, stopKill
			t.Cleanup(func() { stopSelf, stopKill = prevSelf, prevKill })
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
