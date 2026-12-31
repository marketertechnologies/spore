package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/versality/spore/internal/presence/talk"
)

func presenceDirs(t *testing.T) (config, state string) {
	t.Helper()
	config, state = t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", "")
	return config, state
}

func TestPresenceServeOffByDefault(t *testing.T) {
	config, state := presenceDirs(t)
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := presenceServe(context.Background(), args, &out, &errOut)
		return code, out.String() + errOut.String()
	}
	code, out := run()
	if code != 0 || !strings.Contains(out, "is off") || !strings.Contains(out, "spore presence serve --init") {
		t.Errorf("unconfigured: %d %q", code, out)
	}
	for _, dir := range []string{config, state} {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("unconfigured serve created %v", left)
		}
	}

	path := filepath.Join(config, "spore", "presence", "talk.toml")
	if code, out := run("--init"); code != 0 || !strings.Contains(out, path) {
		t.Fatalf("--init: %d %q", code, out)
	}
	cfg, err := talk.LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := run("--init"); code != 1 || strings.Contains(out, cfg.Token) {
		t.Errorf("second --init: %d %q", code, out)
	}

	if err := os.WriteFile(path, []byte("enabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code != 0 || !strings.Contains(out, "is off") {
		t.Errorf("disabled: %d %q", code, out)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code != 1 || !strings.Contains(out, "chmod 600") {
		t.Errorf("loose mode: %d %q", code, out)
	}
}

func TestPresenceReply(t *testing.T) {
	_, state := presenceDirs(t)
	store, err := talk.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(store.Dir, state) {
		t.Fatalf("store outside the scratch state dir: %s", store.Dir)
	}
	m, err := store.Send("alpha", t.TempDir(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	run := func(stdin string, args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := presenceReply(args, strings.NewReader(stdin), &out, &errOut)
		return code, out.String() + errOut.String()
	}
	for _, c := range []struct {
		stdin string
		args  []string
		code  int
	}{
		{args: []string{"--to", m.ID, "from", "args"}, code: 0},
		{stdin: "from stdin\n", args: []string{"--to", m.ID}, code: 0},
		{args: []string{"--to", m.ID, "- one item"}, code: 0},
		{args: []string{"--to=" + m.ID, "--", "--two"}, code: 0},
		{args: []string{"--help"}, code: 0},
		{args: []string{"--to"}, code: 2},
		{args: []string{"--to", "000000000000000000000000", "x"}, code: 1},
		{stdin: strings.Repeat("a", talk.MaxReply+1), args: []string{"--to", m.ID}, code: 1},
		{args: []string{"--to", m.ID}, code: 1},
		{args: []string{"x"}, code: 2},
		{args: []string{"--nope"}, code: 2},
	} {
		if code, out := run(c.stdin, c.args...); code != c.code {
			t.Errorf("reply %v: exit %d (%s), want %d", c.args, code, out, c.code)
		}
	}
	entries, err := store.Recent(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range entries[0].Replies {
		got = append(got, r.Text)
	}
	if want := []string{"from args", "from stdin", "- one item", "--two"}; !slices.Equal(got, want) {
		t.Errorf("replies %q, want %q", got, want)
	}
}
