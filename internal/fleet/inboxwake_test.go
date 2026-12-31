package fleet

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/task"
)

// Input box cells as Claude Code 2.1.358 renders them under
// `capture-pane -p -e`.
const (
	boxRule       = "\x1b[38;5;244m────────────────────────────────\x1b[39m"
	boxBlank      = "\x1b[39m❯\u00a0\x1b[7m \x1b[0m"
	boxGhost      = "\x1b[39m❯\u00a0\x1b[7mT\x1b[0;2mry\x1b[0m \x1b[2m\"refactor\x1b[0m \x1b[2m<filepath>\"\x1b[0m"
	boxTyped      = "\x1b[39m❯\u00a0half typed\x1b[7m \x1b[0m"
	boxCursorHome = "\x1b[39m❯\u00a0\x1b[7mh\x1b[0malf typed"
	boxOneChar    = "\x1b[39m❯\u00a0\x1b[7my\x1b[0m"
	idleFooter    = "  \x1b[38;5;248m⏵⏵ auto mode on (shift+tab to cycle)\x1b[39m"
	busyFooter    = idleFooter + " · esc to interrupt"
)

func boxScreen(above, box, footer string) string {
	return above + "\n\n" + boxRule + "\n" + box + "\n" + boxRule + "\n" + footer
}

const doneAbove = "❯ fix the tests\n\n● Done.\n\n✻ Worked for 2s"

var stuckIdle = boxScreen(doneAbove, boxBlank, idleFooter)

// boxUnsent is the wake line typed but not submitted, wrapped as the
// TUI wraps it.
var boxUnsent = "\x1b[39m❯\u00a0" + strings.Replace(inboxWakeMessage, " Handle what is ", " Handle what is\n  ", 1) + "\x1b[7m \x1b[0m"

type wakeStub struct {
	screens   map[string][]string // successive captures; the last repeats
	state     map[string]paneState
	sent      []string
	submitted []string
	sendErr   error
	now       time.Time
}

const (
	coordSession  = "spore/iw/coordinator"
	workerSession = "spore/iw/w1"
)

func wakeFixture(t *testing.T) (root string, s *wakeStub) {
	t.Helper()
	root = newGitRepoFor(t, "iw")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	flag := filepath.Join(t.TempDir(), "fleet-enabled")
	writeAged(t, filepath.Dir(flag), "fleet-enabled", time.Now())
	t.Setenv("SPORE_FLEET_FLAG", flag)
	s = &wakeStub{screens: map[string][]string{}, state: map[string]paneState{}, now: time.Now()}
	prevC, prevS, prevSend, prevSleep, prevNow, prevFailed := inboxWakeCapture, inboxWakeState, resumeSend, resumeSleep, nowFunc, resumeFailed
	prevSubmit := inboxWakeSubmit
	t.Cleanup(func() {
		inboxWakeSubmit = prevSubmit
		inboxWakeCapture, inboxWakeState, resumeSend, resumeSleep, nowFunc, resumeFailed = prevC, prevS, prevSend, prevSleep, prevNow, prevFailed
	})
	inboxWakeCapture = func(session string) (string, error) {
		q := s.screens[session]
		if len(q) == 0 {
			return "", errors.New("no such session")
		}
		if len(q) > 1 {
			s.screens[session] = q[1:]
		}
		return q[0], nil
	}
	inboxWakeState = func(session string) (paneState, bool) { return s.state[session], true }
	resumeSend = func(session, msg string) (bool, error) {
		if msg != inboxWakeMessage {
			t.Errorf("typed %q", msg)
		}
		s.sent = append(s.sent, session)
		return s.sendErr == nil, s.sendErr
	}
	inboxWakeSubmit = func(session, _ string) (bool, error) {
		s.submitted = append(s.submitted, session)
		return true, nil
	}
	resumeSleep = func(time.Duration) {}
	nowFunc = func() time.Time { return s.now }
	resumeFailed = hooks.FailedPanes
	return root, s
}

func inboxOf(t *testing.T, root, session string) string {
	t.Helper()
	var dir string
	var err error
	if session == coordSession {
		dir, err = task.CoordinatorInboxDirForProject(root)
	} else {
		dir, err = task.InboxDirForProject(root, session[strings.LastIndex(session, "/")+1:])
	}
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeAged writes rel under inbox and back-dates it and its dir.
func writeAged(t *testing.T, inbox, rel string, at time.Time) {
	t.Helper()
	p := filepath.Join(inbox, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"ts":"2026-12-30T00:00:00Z","source":"test","body":"` + filepath.Base(rel) + `"}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{p, filepath.Dir(p)} {
		if err := os.Chtimes(q, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func (s *wakeStub) pass(t *testing.T, root string, sessions ...string) {
	t.Helper()
	var res Result
	wakeStuckInboxes(root, sessions, &res)
	if s.sendErr == nil && len(res.Warnings) > 0 {
		t.Errorf("warnings: %v", res.Warnings)
	}
}

func wakeEvents(t *testing.T) []events.Event {
	t.Helper()
	all, err := events.Read("iw", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var out []events.Event
	for _, e := range all {
		if e.Kind == events.InboxWake {
			out = append(out, e)
		}
	}
	return out
}

func TestInboxWake_StuckMessageIdlePane(t *testing.T) {
	for _, session := range []string{coordSession, workerSession} {
		for name, rel := range map[string]string{
			"inbox": "001.json", "inflight": "inflight/sess-1/001.json", "requeued": "redeliver-001.json",
		} {
			t.Run(session+" "+name, func(t *testing.T) {
				root, s := wakeFixture(t)
				s.screens[session] = []string{stuckIdle}
				writeAged(t, inboxOf(t, root, session), rel, s.now.Add(-2*time.Minute))
				s.pass(t, root, session)
				if len(s.sent) != 1 || s.sent[0] != session {
					t.Fatalf("sent %v, want one wake to %s", s.sent, session)
				}
				ev := wakeEvents(t)
				if len(ev) != 1 || ev[0].Fields["session"] != session || ev[0].Fields["waiting"] != "1" {
					t.Errorf("events = %+v", ev)
				}
			})
		}
	}
}

func TestInboxWake_GhostTextIsAnEmptyBox(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{boxScreen(doneAbove, boxGhost, idleFooter)}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
	s.pass(t, root, coordSession)
	if len(s.sent) != 1 {
		t.Fatalf("sent %v, want a wake past the placeholder", s.sent)
	}
}

// A named session draws its name into the box's upper rule.
func TestInboxWake_NamedSessionBox(t *testing.T) {
	for name, top := range map[string]string{
		"short name": "───────────────────── inbox-check ─",
		"long name":  " a-very-long-session-name-that-will-not-fit-inside-a-sixt… ─",
	} {
		t.Run(name, func(t *testing.T) {
			root, s := wakeFixture(t)
			s.screens[coordSession] = []string{doneAbove + "\n\n" + top + "\n" + boxBlank + "\n" + boxRule + "\n" + idleFooter}
			writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
			s.pass(t, root, coordSession)
			if len(s.sent) != 1 {
				t.Errorf("sent %v", s.sent)
			}
		})
	}
}

// The wake limit's banner is not required, and a reply that talks
// about limits is not a usage-limit banner.
func TestInboxWake_ProseAboutLimitsDoesNotBlock(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{boxScreen("● The usage limit resets at 3pm; the workers resume then.\n\n"+
		"  background hooks hit their wake limit · their output waits for your next message", boxBlank, idleFooter)}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
	s.pass(t, root, coordSession)
	if len(s.sent) != 1 {
		t.Fatalf("sent %v", s.sent)
	}
}

func TestInboxWake_NeverTypes(t *testing.T) {
	banner := func(line string) string {
		return boxScreen("❯ go\n\n● Working on it\n  ⎿  "+line, boxBlank, idleFooter)
	}
	cases := map[string][]string{
		"mid-turn":              {boxScreen("❯ go\n\n✻ Flibbertigibbeting…", boxBlank, busyFooter)},
		"screen still moving":   {boxScreen("● one", boxBlank, idleFooter), boxScreen("● one two", boxBlank, idleFooter)},
		"turn starts meanwhile": {stuckIdle, boxScreen(doneAbove, boxBlank, busyFooter)},
		"limit menu":            {limitMenuScreen},
		"trust prompt":          {trustPromptScreen},
		"question dialog":       {askQuestionScreen},
		"unnumbered dialog":     {boxRule + "\n Pick one\n ❯ Yes\n   No\n"},
		"typed text":            {boxScreen(doneAbove, boxTyped, idleFooter)},
		"cursor at home":        {boxScreen(doneAbove, boxCursorHome, idleFooter)},
		"one typed char":        {boxScreen(doneAbove, boxOneChar, idleFooter)},
		"second line typed":     {boxScreen(doneAbove, boxBlank+"\n  more", idleFooter)},
		"typed after wake line": {boxScreen(doneAbove, boxUnsent+" and", idleFooter)},
		"unsent line, mid-turn": {boxScreen(doneAbove, boxUnsent, busyFooter)},
		"usage limit banner":    {banner("You've hit your limit · resets 1am (UTC)")},
		"wrapped limit banner":  {banner("You've hit your limit ·\n     resets 1am (UTC)")},
		"login error":           {banner("Please run /login · API Error: 401")},
		"shell prompt":          {"$ claude exited\n❯ "},
		"no screen":             nil,
	}
	for name, screens := range cases {
		t.Run(name, func(t *testing.T) {
			root, s := wakeFixture(t)
			s.screens[coordSession] = screens
			writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
			s.pass(t, root, coordSession)
			if len(s.sent)+len(s.submitted) != 0 || len(wakeEvents(t)) != 0 {
				t.Errorf("sent %v submitted %v", s.sent, s.submitted)
			}
		})
	}
}

func TestInboxWake_NotStuckOrNotOurs(t *testing.T) {
	root, s := wakeFixture(t)
	old := s.now.Add(-2 * time.Minute)
	// Waiting too briefly.
	s.screens[coordSession] = []string{stuckIdle}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-30*time.Second))
	// Acked messages are delivered.
	s.screens[workerSession] = []string{stuckIdle}
	writeAged(t, inboxOf(t, root, workerSession), "read/001.json", old)
	// Pilot and role sessions, and another project's, are not looked at.
	others := []string{"spore/pilot/iw", "spore-role/iw/t/engineer", "spore/other/w1"}
	for _, o := range others {
		s.screens[o] = []string{stuckIdle}
	}
	for _, slug := range []string{"iw", "t", "engineer", "w1x"} {
		writeAged(t, inboxOf(t, root, "spore/iw/"+slug), "001.json", old)
	}
	s.pass(t, root, append(others, coordSession, workerSession)...)
	if len(s.sent) != 0 {
		t.Errorf("sent %v", s.sent)
	}
}

func TestInboxWake_PilotProjectIsNeverTyped(t *testing.T) {
	_, s := wakeFixture(t)
	root := newGitRepoFor(t, "pilot")
	s.screens["spore/pilot/w1"] = []string{stuckIdle}
	dir, err := task.InboxDirForProject(root, "w1")
	if err != nil {
		t.Fatal(err)
	}
	writeAged(t, dir, "001.json", s.now.Add(-2*time.Minute))
	s.pass(t, root, "spore/pilot/w1")
	if len(s.sent) != 0 {
		t.Errorf("sent %v", s.sent)
	}
}

func TestInboxWake_CopyModeAndRecordedFailure(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{stuckIdle}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))

	s.state[coordSession] = paneState{InMode: true}
	s.pass(t, root, coordSession)
	s.state[coordSession] = paneState{Started: s.now.Add(-time.Hour)}
	for _, kind := range []hooks.AlertKind{hooks.AlertUsageLimit, hooks.AlertLogin} {
		if err := hooks.RecordFailedPane(hooks.FailedPane{Kind: kind, PaneID: "%9", Session: coordSession, Project: "iw", Ts: s.now.Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
		s.pass(t, root, coordSession)
	}
	if len(s.sent) != 0 {
		t.Fatalf("sent %v", s.sent)
	}
	// A record left by the process the pane ran before does not hold it.
	s.state[coordSession] = paneState{Started: s.now}
	s.pass(t, root, coordSession)
	if len(s.sent) != 1 {
		t.Errorf("sent %v after respawn", s.sent)
	}
}

// A claim made before the pane's process started was made by an agent
// that is gone; no wake delivers it.
func TestInboxWake_OrphanedClaimIgnored(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{stuckIdle}
	s.state[coordSession] = paneState{Started: s.now.Add(-3 * time.Minute)}
	writeAged(t, inboxOf(t, root, coordSession), "inflight/old/001.json", s.now.Add(-10*time.Minute))
	s.pass(t, root, coordSession)
	if len(s.sent) != 0 {
		t.Errorf("sent %v", s.sent)
	}
}

// A claim an earlier session of the same process left (Escape, then
// /clear) is never delivered or acked: the pane is woken for it three
// times, and it holds back no later message.
func TestInboxWake_ClaimOfEarlierSessionIsGivenUp(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{stuckIdle}
	s.state[coordSession] = paneState{Started: s.now.Add(-time.Hour)}
	inbox := inboxOf(t, root, coordSession)
	writeAged(t, inbox, "inflight/old/001.json", s.now.Add(-2*time.Minute))
	start := s.now
	at := func(d time.Duration, want int) {
		t.Helper()
		s.now = start.Add(d)
		s.pass(t, root, coordSession)
		if len(s.sent) != want {
			t.Fatalf("at +%s: %d wakes, want %d", d, len(s.sent), want)
		}
	}
	at(0, 1)
	at(5*time.Minute, 2)
	at(10*time.Minute, 3)
	at(2*time.Hour, 3)
	at(20*time.Hour, 3)
	writeAged(t, inbox, "002.json", start.Add(20*time.Hour))
	at(20*time.Hour+2*time.Minute, 4)
	// The unclaimed one keeps its retries; the old claim stays out.
	at(20*time.Hour+7*time.Minute, 5)
	at(20*time.Hour+12*time.Minute, 6)
	at(21*time.Hour+12*time.Minute, 7)
	ev := wakeEvents(t)
	if got := ev[len(ev)-1].Fields["waiting"]; got != "1" {
		t.Errorf("waiting = %s, want the new message only", got)
	}
}

func TestInboxWake_RateLimit(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{stuckIdle}
	inbox := inboxOf(t, root, coordSession)
	writeAged(t, inbox, "001.json", s.now.Add(-2*time.Minute))
	start := s.now
	at := func(d time.Duration, want int) {
		t.Helper()
		s.now = start.Add(d)
		s.pass(t, root, coordSession)
		if len(s.sent) != want {
			t.Fatalf("at +%s: %d wakes, want %d", d, len(s.sent), want)
		}
	}
	at(0, 1)
	at(time.Minute, 1)
	// A new message does not reopen the window while the old one waits.
	writeAged(t, inbox, "002.json", start)
	at(4*time.Minute, 1)
	at(5*time.Minute, 2)
	at(10*time.Minute, 3)
	// After the quick retries: hourly.
	at(20*time.Minute, 3)
	at(69*time.Minute, 3)
	at(70*time.Minute, 4)
	// Once the woken messages are gone, a new stuck one is not held.
	for _, n := range []string{"001.json", "002.json"} {
		if err := os.Remove(filepath.Join(inbox, n)); err != nil {
			t.Fatal(err)
		}
	}
	writeAged(t, inbox, "003.json", start.Add(68*time.Minute))
	at(71*time.Minute, 5)
}

func TestInboxWake_SendFailureIsRecordedAndRateLimited(t *testing.T) {
	root, s := wakeFixture(t)
	s.sendErr = errors.New("not submitted")
	s.screens[coordSession] = []string{stuckIdle}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
	s.pass(t, root, coordSession)
	s.pass(t, root, coordSession)
	ev := wakeEvents(t)
	if len(s.sent) != 1 || len(ev) != 1 || !strings.Contains(ev[0].Detail, "not submitted") {
		t.Errorf("sent %v events %+v", s.sent, ev)
	}
}

// A wake whose Enter never landed leaves the line in the box: the next
// one presses Enter instead of typing it again.
func TestInboxWake_UnsentLineIsSubmitted(t *testing.T) {
	root, s := wakeFixture(t)
	s.sendErr = errors.New("not submitted")
	s.screens[coordSession] = []string{stuckIdle}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
	s.pass(t, root, coordSession)

	s.sendErr = nil
	s.screens[coordSession] = []string{boxScreen(doneAbove, boxUnsent, idleFooter)}
	s.pass(t, root, coordSession)
	if len(s.submitted) != 0 {
		t.Fatalf("submitted inside the rate limit: %v", s.submitted)
	}
	s.now = s.now.Add(inboxWakeEvery)
	s.pass(t, root, coordSession)
	if len(s.sent) != 1 || len(s.submitted) != 1 {
		t.Fatalf("sent %v submitted %v, want one of each", s.sent, s.submitted)
	}
	if ev := wakeEvents(t); len(ev) != 2 || ev[1].Detail != "submitted the typed wake line" || ev[1].Fields["attempt"] != "2" {
		t.Errorf("events %+v", ev)
	}
}

// idleNow is paneIdle for a pane with an empty box.
func idleNow(session string) bool {
	unsent, ok := paneIdle(session)
	return ok && !unsent
}

// drainStop runs the watch-inbox Stop hook and returns what it printed.
func drainStop(t *testing.T, inbox string) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdout
	os.Stdout = w
	err = hooks.WatchInboxAt(inbox, "sess-1")
	os.Stdout = prev
	_ = w.Close()
	if err != nil && !errors.Is(err, hooks.ErrWake) {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(r)
	return string(out)
}

// The wake-limit sequence against the real inbox hook: the parked
// output rides the typed line's turn, whose Stop hook acks it and
// drains the rest. Every message reaches the model once.
func TestInboxWake_DeliversEachMessageOnce(t *testing.T) {
	t.Setenv("WATCH_TIMEOUT", "0")
	root, s := wakeFixture(t)
	inbox := inboxOf(t, root, coordSession)
	s.screens[coordSession] = []string{stuckIdle}

	writeAged(t, inbox, "010.json", s.now)
	parked := drainStop(t, inbox) // claimed and printed, never shown
	writeAged(t, inbox, "011.json", s.now)

	s.now = s.now.Add(2 * time.Minute)
	s.pass(t, root, coordSession)
	if len(s.sent) != 1 {
		t.Fatalf("sent %v", s.sent)
	}
	model := parked              // Claude Code attaches it to the typed line
	model += drainStop(t, inbox) // that turn ends: ack 010, deliver 011
	model += drainStop(t, inbox) // and the next: ack 011
	s.now = s.now.Add(time.Hour)
	s.pass(t, root, coordSession)

	for _, m := range []string{"010.json", "011.json"} {
		if n := strings.Count(model, m); n != 1 {
			t.Errorf("%s reached the model %d times:\n%s", m, n, model)
		}
		if _, err := os.Stat(filepath.Join(inbox, "read", m)); err != nil {
			t.Errorf("%s not acked: %v", m, err)
		}
	}
	if len(s.sent) != 1 {
		t.Errorf("woken again with nothing waiting: %v", s.sent)
	}
}

func TestInboxWake_FleetStoppedMidPass(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{stuckIdle}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
	t.Setenv("SPORE_FLEET_FLAG", filepath.Join(t.TempDir(), "absent"))
	var res Result
	wakeStuckInboxes(root, []string{coordSession}, &res)
	if len(s.sent) != 0 || !res.Disabled {
		t.Errorf("sent %v disabled %v", s.sent, res.Disabled)
	}
}

// The styled capture, pane state and verified send against a real
// tmux pane drawing Claude Code's input box.
func TestInboxWake_RealPane(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	dir := t.TempDir()
	got := filepath.Join(dir, "typed")
	script := filepath.Join(dir, "tui.sh")
	rule := strings.Repeat("─", 32)
	body := "#!/bin/sh\ndraw() { printf '\\033[2J\\033[H● Done.\\n\\n" + rule + "\\n❯ \\033[2mTry something\\033[0m\\n" + rule + "\\n'; }\n" +
		"draw\nwhile IFS= read -r line; do printf '%s\\n' \"$line\" >> " + got + "; draw; done\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	const session = "inboxwake-real"
	if out, err := exec.Command("tmux", "-L", testTmuxSocket, "new-session", "-d", "-s", session, "-x", "120", "-y", "30", "sh "+script).CombinedOutput(); err != nil {
		t.Fatalf("tmux: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", testTmuxSocket, "kill-session", "-t", session).Run() })
	deadline := time.Now().Add(5 * time.Second)
	for !idleNow(session) {
		if time.Now().After(deadline) {
			screen, _ := capturePaneStyled(session)
			t.Fatalf("pane never idle:\n%q", screen)
		}
		time.Sleep(100 * time.Millisecond)
	}
	state, ok := tmuxPaneState(session)
	if !ok || state.InMode || time.Since(state.Started) > time.Minute || time.Since(state.Started) < -2*time.Second {
		t.Errorf("state = %+v %v", state, ok)
	}
	if ok, err := sendWakeVerified(session, inboxWakeMessage); err != nil || !ok {
		t.Fatalf("send = %v %v", ok, err)
	}
	b, err := os.ReadFile(got)
	if err != nil || strings.Count(string(b), inboxWakeMessage) != 1 {
		t.Errorf("pane read %q, %v", b, err)
	}
}

// Agents can write the dir the wake record is in, and the pass runs
// outside their sandbox.
func TestInboxWake_PlantedLinksAreNotWrittenThrough(t *testing.T) {
	root, s := wakeFixture(t)
	s.screens[coordSession] = []string{boxScreen(doneAbove, boxBlank, idleFooter)}
	writeAged(t, inboxOf(t, root, coordSession), "001.json", s.now.Add(-2*time.Minute))
	state, err := task.StateDirForProject(root)
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(state, "fleet", "inbox-wake", "coordinator.json")
	victim := filepath.Join(t.TempDir(), "victim")
	writeAged(t, filepath.Dir(victim), "victim", s.now)
	before, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{record, record + ".tmp"} {
		if err := os.Symlink(victim, p); err != nil {
			t.Fatal(err)
		}
	}
	s.pass(t, root, coordSession)
	if len(s.sent) != 1 {
		t.Fatalf("sent %v, want a wake", s.sent)
	}
	if after, err := os.ReadFile(victim); err != nil || string(after) != string(before) {
		t.Errorf("victim overwritten: %q, %v", after, err)
	}
	if fi, err := os.Lstat(record); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("record not replaced: %v, %v", fi, err)
	}

	// A linked record dir is refused, and nothing typed.
	elsewhere := t.TempDir()
	if err := os.RemoveAll(filepath.Dir(record)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Dir(record)); err != nil {
		t.Fatal(err)
	}
	var res Result
	s.now = s.now.Add(inboxWakeSlow)
	wakeStuckInboxes(root, []string{coordSession}, &res)
	if left, _ := os.ReadDir(elsewhere); len(left) != 0 || len(s.sent) != 1 || len(res.Warnings) != 1 {
		t.Errorf("linked dir: wrote %v, sent %v, warnings %v", left, s.sent, res.Warnings)
	}
}
