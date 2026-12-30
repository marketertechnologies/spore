package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/events"
)

func TestPresenceBriefCommand(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", "")
	root := filepath.Join(t.TempDir(), "web")
	events.NoteRoot("web", root)
	t.Chdir(t.TempDir())
	if err := events.Append("web", events.Event{Kind: events.TaskDone, Slug: "add-retry", TS: time.Now().Add(-30 * time.Hour)}); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := runPresenceBrief(args, &out, &errOut)
		return code, out.String(), errOut.String()
	}

	code, out, errOut := run()
	if code != 0 || !strings.Contains(out, "I could not read all the state of web.") {
		t.Errorf("missing project root: exit %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = run("--json", "--since", "2d", "--project", "web")
	var b struct {
		Speech   string `json:"speech"`
		Finished []struct {
			Task string `json:"task"`
		} `json:"finished"`
	}
	if err := json.Unmarshal([]byte(out), &b); code != 0 || err != nil {
		t.Fatalf("--json: exit %d, %v\n%s%s", code, err, out, errOut)
	}
	if len(b.Finished) != 1 || b.Finished[0].Task != "add-retry" || !strings.Contains(b.Speech, "add retry is done") {
		t.Errorf("--since 2d: %+v", b)
	}

	for _, args := range [][]string{{"--since", "soon"}, {"--since", "-1h"}, {"--nope"}, {"extra"}} {
		if code, out, errOut := run(args...); code != 2 || out != "" || errOut == "" {
			t.Errorf("%v: exit %d, stdout %q", args, code, out)
		}
	}
	if code, out, _ := run("--help"); code != 0 || out != presenceBriefUsage {
		t.Errorf("--help: exit %d %q", code, out)
	}
}

func TestPresenceDispatch(t *testing.T) {
	for _, c := range []struct {
		args []string
		want int
	}{
		{nil, 2},
		{[]string{"nope"}, 2},
		{[]string{"help"}, 0},
		{[]string{"brief", "--help"}, 0},
	} {
		if got := runPresence(c.args); got != c.want {
			t.Errorf("runPresence(%q) = %d, want %d", c.args, got, c.want)
		}
	}
}
