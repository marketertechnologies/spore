package main

import (
	"io/fs"
	"path/filepath"
	"testing"
)

func TestPresenceNotifyUnconfigured(t *testing.T) {
	state := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", state)
	for _, args := range [][]string{nil, {"--dry-run"}, {"--test"}} {
		if code := runPresenceNotify(args); code != 0 {
			t.Errorf("%v: exit = %d, want 0", args, code)
		}
	}
	err := filepath.WalkDir(state, func(path string, _ fs.DirEntry, err error) error {
		if path != state {
			t.Errorf("wrote %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
