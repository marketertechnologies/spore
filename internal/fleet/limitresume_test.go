package fleet

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/task"
)

// Captured-style screens. Each has an echoed prompt in the transcript
// above, which must never be mistaken for the input box.
const (
	inputBoxScreen = "❯ fix the tests\n\n● Done.\n\n" +
		"────────────────────────────────\n❯ \n────────────────────────────────\n  ? for shortcuts"

	limitMenuScreen = "❯ fix the tests\n\n● Working on it\n" +
		"  ⎿  You've hit your limit · resets 1am (UTC)\n\n" +
		"────────────────────────────────\n" +
		" What do you want to do?\n\n" +
		" ❯ 1. Stop and wait for limit to reset\n" +
		"   2. Request more\n" +
		"   3. Upgrade your plan\n\n" +
		" Enter to confirm · Esc to cancel"

	trustPromptScreen = "────────────────────────────────\n" +
		" Do you trust the files in this folder?\n\n" +
		" /home/u/project\n\n" +
		" ❯ 1. Yes, proceed\n" +
		"   2. No, exit\n\n" +
		" Enter to confirm · Esc to exit"

	limitMenuBareScreen = "● Working on it\n" +
		"  ⎿  You've hit your limit · resets 1am (UTC)\n\n" +
		"────────────────────────────────\n" +
		" What do you want to do?\n\n" +
		" ❯ 1. Stop and wait\n" +
		"   2. Upgrade your plan\n"

	// The limit menu drawn with no rule framing it.
	limitMenuNoRuleScreen = "❯ fix the tests\n\n● Working on it\n" +
		"  ⎿  You've hit your limit · resets 1am (UTC)\n\n" +
		" What do you want to do?\n\n" +
		" ❯ 1. Stop and wait for limit to reset\n" +
		"   2. Request more\n\n" +
		" Enter to confirm · Esc to cancel"

	limitMenuNoRuleBareScreen = "● Working on it\n" +
		"  ⎿  You've hit your limit · resets 1am (UTC)\n" +
		" What do you want to do?\n" +
		" ❯ 1. Stop and wait\n" +
		"   2. Upgrade your plan\n"

	rateLimitQuestionScreen = "● I need a decision about the client.\n\n" +
		"────────────────────────────────\n" +
		" Which rate limit should the client use?\n\n" +
		" ❯ 1. 10 per second (the API limit)\n" +
		"   2. 5 per second\n\n" +
		" Enter to select · Esc to cancel"

	askQuestionScreen = "❯ pick a db\n\n● I need a decision.\n\n" +
		"────────────────────────────────\n" +
		" Which database should we use?\n\n" +
		" ❯ 1. Postgres\n     Relational, battle-tested.\n" +
		"   2. SQLite\n     Embedded.\n" +
		"   3. Type something.\n\n" +
		" Enter to select · Esc to cancel"
)

func TestInputDetectionRejectsMenus(t *testing.T) {
	cases := []struct {
		name               string
		screen             string
		input, menu, limit bool
	}{
		{"input box", inputBoxScreen, true, false, false},
		{"limit menu", limitMenuScreen, false, true, true},
		{"trust prompt", trustPromptScreen, false, true, false},
		{"AskUserQuestion", askQuestionScreen, false, true, false},
		{"option on the line below", "─────\n Pick\n ❯ Yes\n   2. No\n", false, true, false},
		{"limit menu, bare options under the banner", limitMenuBareScreen, false, true, true},
		{"question about a rate limit", rateLimitQuestionScreen, false, true, false},
		{"limit menu with no rule", limitMenuNoRuleScreen, false, true, true},
		{"limit menu with no rule, bare options under the banner", limitMenuNoRuleBareScreen, false, true, true},
		{"no rule, transcript rule above the banner", "● Done\n────────\n● Working on it\n" +
			"  ⎿  You've hit your limit · resets 1am (UTC)\n What do you want to do?\n ❯ 1. Stop and wait\n   2. Upgrade your plan\n", false, true, true},
		{"no rule, question about a rate limit", strings.ReplaceAll(rateLimitQuestionScreen, "────────────────────────────────\n", ""), false, true, false},
		{"no rule, header with no limit option or banner", "● Done.\n\n What do you want to do?\n\n ❯ 1. Keep going\n   2. Stop\n", false, true, false},
		{"no rule, banner beyond the window", "  ⎿  You've hit your limit · resets 1am (UTC)\n" + strings.Repeat("● line\n", limitMenuWindow) +
			" What do you want to do?\n ❯ 1. Stop and wait\n   2. Upgrade your plan\n", false, true, false},
		{"question after the model mentioned a limit", "● The file is over the size limit; it resets nothing.\n\n" +
			"────────\n Which option?\n\n ❯ 1. Split it\n   2. Leave it\n", false, true, false},
	}
	for _, c := range cases {
		if got := hasInputPrompt(c.screen); got != c.input {
			t.Errorf("%s: hasInputPrompt = %v, want %v", c.name, got, c.input)
		}
		if got := menuOnScreen(c.screen); got != c.menu {
			t.Errorf("%s: menuOnScreen = %v, want %v", c.name, got, c.menu)
		}
		if got := limitMenuShowing(c.screen); got != c.limit {
			t.Errorf("%s: limitMenuShowing = %v, want %v", c.name, got, c.limit)
		}
	}
	if region, ok := lastInputRegion(inputBoxScreen); !ok || strings.Contains(region, "fix the tests") {
		t.Errorf("input region = %q %v; want the empty box, not the echoed prompt", region, ok)
	}
}

func TestResumePane_DismissesLimitMenuThenWakes(t *testing.T) {
	for name, screen := range map[string]string{"ruled": limitMenuScreen, "no rule": limitMenuNoRuleScreen} {
		s := &nudgeStub{
			screens:     map[string]string{"t": screen},
			afterEscape: map[string]string{"t": inputBoxScreen},
		}
		stubResumeSeams(t, s)
		menu, ok, err := resumePane("t")
		if err != nil || !ok || !menu {
			t.Fatalf("%s: resumePane = %v %v %v", name, menu, ok, err)
		}
		if strings.Join(s.keys, ",") != "t: Escape" || len(s.sent) != 1 {
			t.Errorf("%s: keys %v sent %v; want one Escape then the wake", name, s.keys, s.sent)
		}
	}
}

func TestResumePane_StuckMenuSendsNothing(t *testing.T) {
	s := &nudgeStub{screens: map[string]string{"t": limitMenuScreen}}
	stubResumeSeams(t, s)
	_, ok, err := resumePane("t")
	if !errors.Is(err, errMenuStuck) || ok {
		t.Fatalf("resumePane = %v %v, want errMenuStuck", ok, err)
	}
	if len(s.sent) != 0 {
		t.Errorf("wake sent with the menu still open: %v", s.sent)
	}
}

func TestResumePane_LeavesOtherMenusAlone(t *testing.T) {
	for _, screen := range []string{trustPromptScreen, askQuestionScreen} {
		s := &nudgeStub{screens: map[string]string{"t": screen}}
		stubResumeSeams(t, s)
		if _, _, err := resumePane("t"); !errors.Is(err, errOtherMenu) {
			t.Errorf("err = %v, want errOtherMenu", err)
		}
		if len(s.keys)+len(s.sent) != 0 {
			t.Errorf("typed into an operator dialog: keys %v sent %v", s.keys, s.sent)
		}
	}
}

func limitFixture(t *testing.T) (root string, s *nudgeStub, now *time.Time) {
	t.Helper()
	root = newGitRepoFor(t, "lp")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	s = &nudgeStub{
		panes: map[string]string{"%1": "spore-role/lp/t/engineer"},
		sessions: []string{
			"spore-role/lp/t/engineer", "spore/lp/w1", "spore/lp/healthy", "spore/other/w1",
		},
		screens: map[string]string{
			"%1":               limitMenuScreen,
			"spore/lp/w1":      limitMenuScreen,
			"spore/lp/healthy": inputBoxScreen,
			"spore/other/w1":   limitMenuScreen,
		},
		afterEscape: map[string]string{"%1": inputBoxScreen, "spore/lp/w1": inputBoxScreen},
	}
	stubResumeSeams(t, s)
	prevFailed, prevNow := resumeFailed, nowFunc
	resumeFailed = hooks.FailedPanes
	tnow := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	now = &tnow
	nowFunc = func() time.Time { return *now }
	t.Cleanup(func() { resumeFailed, nowFunc = prevFailed, prevNow })
	if err := hooks.RecordFailedPane(hooks.FailedPane{Kind: hooks.AlertUsageLimit, PaneID: "%1",
		Session: "spore-role/lp/t/engineer", Project: "lp", Ts: tnow}); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.ScheduleLimitResume("lp", "resets 1am (UTC)", tnow); err != nil {
		t.Fatal(err)
	}
	return root, s, now
}

func firedEvents(t *testing.T) []events.Event {
	t.Helper()
	all, err := events.Read("lp", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var out []events.Event
	for _, e := range all {
		if e.Kind == events.LimitResumeFired {
			out = append(out, e)
		}
	}
	return out
}

func TestResumeLimitedPanes_FiresOnceDue(t *testing.T) {
	root, s, now := limitFixture(t)

	resumeLimitedPanes(root)
	if len(s.keys)+len(s.sent) != 0 {
		t.Fatalf("fired before the reset: keys %v sent %v", s.keys, s.sent)
	}

	*now = time.Date(2026, 11, 29, 1, 6, 0, 0, time.UTC)
	resumeLimitedPanes(root)
	if len(s.sent) != 2 || !strings.HasPrefix(s.sent[0], "%1: ") || !strings.HasPrefix(s.sent[1], "spore/lp/w1: ") {
		t.Errorf("sent %v; want the recorded pane, then the screen-scanned one (not the other project)", s.sent)
	}
	if cur, ok := hooks.LoadLimitResume("lp"); !ok || cur.Pending() || cur.FiredAt.IsZero() {
		t.Errorf("resume after every pane woke = %+v %v; want kept as spent", cur, ok)
	}
	if left, _ := hooks.FailedPanes(); len(left) != 0 {
		t.Errorf("records left: %+v", left)
	}
	evs := firedEvents(t)
	if len(evs) != 1 || evs[0].Detail != "resumed" || evs[0].Fields["resumed"] != "2" ||
		!strings.Contains(evs[0].Fields["panes"], "usage limit menu dismissed") {
		t.Errorf("fired events = %+v", evs)
	}
}

func TestResumeLimitedPanes_RetriesStuckPanesThenGivesUp(t *testing.T) {
	root, s, now := limitFixture(t)
	delete(s.afterEscape, "spore/lp/w1")
	*now = time.Date(2026, 11, 29, 1, 6, 0, 0, time.UTC)
	resumeLimitedPanes(root)
	sched, ok := hooks.LoadLimitResume("lp")
	if !ok || sched.Retries != 1 || !sched.FireAt.Equal(now.Add(hooks.LimitRetryEvery)) {
		t.Fatalf("retry schedule = %+v %v", sched, ok)
	}
	if evs := firedEvents(t); len(evs) != 1 || evs[0].Detail != "retry" || !strings.Contains(evs[0].Fields["stuck"], "spore/lp/w1") {
		t.Errorf("fired events = %+v", evs)
	}

	sched.Retries = hooks.LimitRetryMax - 1
	if err := hooks.SaveLimitResume("lp", sched); err != nil {
		t.Fatal(err)
	}
	*now = sched.FireAt
	resumeLimitedPanes(root)
	if cur, ok := hooks.LoadLimitResume("lp"); !ok || !cur.GaveUp {
		t.Errorf("resume past the retry cap = %+v %v; want given up", cur, ok)
	}
	if evs := firedEvents(t); evs[len(evs)-1].Detail != "gave up" {
		t.Errorf("last fired event = %+v", evs[len(evs)-1])
	}
}

func TestNudge_LimitMenuBeforeResetSkipsUnlessForced(t *testing.T) {
	s := &nudgeStub{
		sessions:    []string{"spore/p/w1"},
		screens:     map[string]string{"spore/p/w1": strings.Replace(limitMenuScreen, "resets 1am (UTC)", "resets "+time.Now().Add(3*time.Hour).UTC().Format("3:04pm")+" (UTC)", 1)},
		afterEscape: map[string]string{"spore/p/w1": inputBoxScreen},
	}
	stubNudge(t, s)
	res, err := Nudge(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nudged) != 0 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "resets at") {
		t.Fatalf("unforced: %+v", res)
	}
	if len(s.keys)+len(s.sent) != 0 {
		t.Fatalf("typed before reset: keys %v sent %v", s.keys, s.sent)
	}
	res, err = Nudge(false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nudged) != 1 || !strings.Contains(res.Nudged[0], "usage limit menu") || len(s.sent) != 1 {
		t.Fatalf("forced: %+v sent %v", res, s.sent)
	}
	if strings.Join(s.keys, ",") != "spore/p/w1: Escape" {
		t.Errorf("keys = %v", s.keys)
	}
}

func TestCheckRoleStall_ReportsLimitWaitOnce(t *testing.T) {
	root, inbox := livenessFixture(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := stubPanes(t)
	ns := &nudgeStub{screens: map[string]string{}}
	stubResumeSeams(t, ns)
	prevFailed := resumeFailed
	resumeFailed = func() ([]hooks.FailedPane, error) { return nil, nil }
	t.Cleanup(func() { resumeFailed = prevFailed })

	spec := EngineerSpec(root, "demo")
	session, _ := spec.SessionName()
	f.now = time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	f.panes[session] = &paneProbe{Exists: true, Command: "claude", Created: f.now, Content: limitMenuScreen}
	ns.screens[session] = limitMenuScreen
	ns.afterEscape = map[string]string{session: inputBoxScreen}
	ns.sessions = []string{session}
	expected := task.EngineerResponsePath(root, "demo", 1)
	for range 4 {
		if err := checkRoleStall(spec, 0, expected, time.Minute); err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(10 * time.Minute)
	}
	bodies := envBodies(t, inbox)
	if len(bodies) != 1 || !strings.Contains(bodies[0], "waiting for usage limit, resets at") || strings.Contains(bodies[0], "stalled") {
		t.Fatalf("notices = %q, want one limit wait", bodies)
	}
	if _, ok := hooks.LoadLimitResume("demo-project"); !ok {
		t.Error("no schedule made for a pane the hook missed")
	}
	if len(ns.sent) != 0 {
		t.Errorf("woke before reset: %v", ns.sent)
	}

	f.now = time.Date(2026, 11, 29, 1, 10, 0, 0, time.UTC)
	if err := checkRoleStall(spec, 0, expected, time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(ns.sent) != 1 || strings.Join(ns.keys, ",") != session+": Escape" {
		t.Errorf("after reset: keys %v sent %v; want the resume path", ns.keys, ns.sent)
	}
	if n := len(envBodies(t, inbox)); n != 1 {
		t.Errorf("notices after reset = %d, want 1", n)
	}
}

// A woken pane that hits the limit again re-arms the schedule through
// its StopFailure while the tick is still waking the others; the tick
// must not delete or overwrite that newer schedule.
func TestResumeLimitedPanes_KeepsScheduleRearmedMidTick(t *testing.T) {
	for name, banner := range map[string]string{
		"same reset": "You've hit your limit · resets 1am (UTC)",
		"no reset":   "API Error: Server is temporarily limiting requests",
	} {
		t.Run(name, func(t *testing.T) {
			root, s, now := limitFixture(t)
			*now = time.Date(2026, 11, 29, 1, 6, 0, 0, time.UTC)
			inner := resumeSend
			resumeSend = func(target, msg string) (bool, error) {
				ok, err := inner(target, msg)
				if target == "%1" {
					if _, err := hooks.ScheduleLimitResume("lp", banner, *now); err != nil {
						t.Fatal(err)
					}
				}
				return ok, err
			}
			resumeLimitedPanes(root)
			if len(s.sent) != 2 {
				t.Fatalf("sent %v", s.sent)
			}
			sched, ok := hooks.LoadLimitResume("lp")
			if !ok || !sched.FireAt.Equal(now.Add(hooks.LimitRetryEvery)) || sched.Retries != 1 {
				t.Fatalf("schedule after tick = %+v %v; want the re-armed retry", sched, ok)
			}
			evs := firedEvents(t)
			if len(evs) != 1 || !strings.Contains(evs[0].Detail, "re-armed") {
				t.Errorf("fired events = %+v", evs)
			}
		})
	}
}

func TestResumeLimitedPanes_GivesUpPastRetryCapWithoutWaking(t *testing.T) {
	root, s, now := limitFixture(t)
	sched, _ := hooks.LoadLimitResume("lp")
	sched.Retries = hooks.LimitRetryMax
	if err := hooks.SaveLimitResume("lp", sched); err != nil {
		t.Fatal(err)
	}
	*now = sched.FireAt
	resumeLimitedPanes(root)
	if len(s.keys)+len(s.sent) != 0 {
		t.Errorf("woke past the cap: keys %v sent %v", s.keys, s.sent)
	}
	if cur, ok := hooks.LoadLimitResume("lp"); !ok || !cur.GaveUp {
		t.Errorf("resume past the cap = %+v %v; want given up", cur, ok)
	}
	if evs := firedEvents(t); len(evs) != 1 || evs[0].Detail != "gave up" {
		t.Errorf("fired events = %+v", evs)
	}
}

// C1.1: a pane refused again after every wake ends in a give-up instead
// of being woken every 30 minutes forever.
func TestResumeLimitedPanes_RestopLoopGivesUp(t *testing.T) {
	root, _, now := limitFixture(t)
	s, _ := hooks.LoadLimitResume("lp")
	*now = s.FireAt
	for i := 0; i < hooks.LimitRetryMax+2; i++ {
		resumeLimitedPanes(root)
		cur, _ := hooks.LoadLimitResume("lp")
		if cur.GaveUp {
			if evs := firedEvents(t); evs[len(evs)-1].Detail != "gave up" {
				t.Errorf("last event = %+v", evs[len(evs)-1])
			}
			return
		}
		// The woken pane is refused again seconds after the pass.
		*now = now.Add(5 * time.Second)
		if _, err := hooks.ScheduleLimitResume("lp", "API Error: Server is temporarily limiting requests", *now); err != nil {
			t.Fatal(err)
		}
		if err := hooks.RecordFailedPane(hooks.FailedPane{Kind: hooks.AlertUsageLimit, PaneID: "%1",
			Session: "spore-role/lp/t/engineer", Project: "lp", Ts: *now}); err != nil {
			t.Fatal(err)
		}
		cur, _ = hooks.LoadLimitResume("lp")
		*now = cur.FireAt
	}
	t.Fatal("never gave up")
}

// C1.3: a recorded pane resumed by hand is not typed into.
func TestResumeLimitedPanes_SkipsRecordOfWorkingPane(t *testing.T) {
	root, s, now := limitFixture(t)
	s.screens["%1"] = inputBoxScreen
	*now = time.Date(2026, 11, 29, 1, 6, 0, 0, time.UTC)
	resumeLimitedPanes(root)
	for _, m := range s.sent {
		if strings.HasPrefix(m, "%1: ") {
			t.Errorf("woke a working pane: %v", s.sent)
		}
	}
	if left, _ := hooks.FailedPanes(); len(left) != 0 {
		t.Errorf("stale record kept: %+v", left)
	}
}

// C1.2: the operator's nudge hours after the reset is not skipped as
// "resets tomorrow" because the old banner is still on screen.
func TestNudge_OldBannerAfterResetIsNotSkipped(t *testing.T) {
	past := time.Now().Add(-3 * time.Hour).UTC().Format("3:04pm")
	s := &nudgeStub{
		sessions:    []string{"spore/p/w1"},
		screens:     map[string]string{"spore/p/w1": strings.Replace(limitMenuScreen, "resets 1am (UTC)", "resets "+past+" (UTC)", 1)},
		afterEscape: map[string]string{"spore/p/w1": inputBoxScreen},
	}
	stubNudge(t, s)
	res, err := Nudge(false, false)
	if err != nil || len(res.Nudged) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// C1.7: agent output naming a clock time is not the limit's reset.
func TestLastResetLineNeedsTheLimit(t *testing.T) {
	screen := "  ⎿  You've hit your limit · resets 1am (UTC)\n● The cache resets at 23:00 nightly.\n"
	if got := lastResetLine(screen); !strings.Contains(got, "1am") {
		t.Errorf("lastResetLine = %q", got)
	}
}

// C1.5: a leftover record of a pane resumed by hand does not mask a
// later real stall.
func TestCheckRoleStall_StaleLimitRecordFallsThrough(t *testing.T) {
	root, inbox := livenessFixture(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := stubPanes(t)
	ns := &nudgeStub{screens: map[string]string{}}
	stubResumeSeams(t, ns)
	prevFailed := resumeFailed
	resumeFailed = hooks.FailedPanes
	t.Cleanup(func() { resumeFailed = prevFailed })
	spec := EngineerSpec(root, "demo")
	session, _ := spec.SessionName()
	if err := hooks.RecordFailedPane(hooks.FailedPane{Kind: hooks.AlertUsageLimit, PaneID: "%5", Session: session, Project: "demo-project", Ts: f.now}); err != nil {
		t.Fatal(err)
	}
	f.panes[session] = &paneProbe{Exists: true, Command: "claude", Created: f.now, Content: "idle work\n───\n❯ \n───"}
	expected := task.EngineerResponsePath(root, "demo", 1)
	for _, d := range []time.Duration{0, 25 * time.Minute} {
		f.now = f.now.Add(d)
		if err := checkRoleStall(spec, 0, expected, 20*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	bodies := envBodies(t, inbox)
	if len(bodies) != 1 || !strings.Contains(bodies[0], "stalled") {
		t.Errorf("notices = %q, want a stall", bodies)
	}
	if left, _ := hooks.FailedPanes(); len(left) != 0 {
		t.Errorf("stale record kept: %+v", left)
	}
}

func TestStoppedOnLimit_LaterTurnClearsBanner(t *testing.T) {
	banner := "● Working on it\n  ⎿  You've hit your limit · resets 1am (UTC)\n\n"
	box := "────────\n❯ \n────────\n"
	cases := map[string]bool{
		banner + box: true,
		banner + "❯ continue\n\n● Done.\n\n" + box:     false,
		banner + "● Done.\n\n" + box:                   false,
		"● You've hit your limit · resets 1am\n" + box: true,
	}
	for screen, want := range cases {
		if got := stoppedOnLimit(screen); got != want {
			t.Errorf("stoppedOnLimit(%q) = %v, want %v", screen, got, want)
		}
	}
}

func TestWakeMenuChecksTellPastedListFromMenu(t *testing.T) {
	msg := "1. rebase onto main\n2. rerun tests"
	pasted := "● Done.\n\n────────\n❯ 1. rebase onto main\n  2. rerun tests\n────────\n  ? for shortcuts"
	if !menuOnScreen(pasted) {
		t.Fatal("fixture: a pasted numbered list should read as a menu option")
	}
	if menuBlocksEnter(pasted, msg) {
		t.Error("the pasted numbered list blocked Enter")
	}
	if wakeSubmitted(pasted, msg) {
		t.Error("pending pasted list read as submitted")
	}
	if !menuBlocksEnter(limitMenuScreen, msg) || !menuBlocksEnter(askQuestionScreen, NudgeMessage) {
		t.Error("a real menu did not block Enter")
	}

	landed := "❯ " + NudgeMessage + "\n\n" + strings.TrimPrefix(limitMenuScreen, "❯ fix the tests\n\n")
	before := echoCount(inputBoxScreen, NudgeMessage)
	if !wakeLandedBeforeMenu(landed, NudgeMessage, before) {
		t.Error("wake echoed above a limit menu that opened after Enter not counted as delivered")
	}
	if wakeLandedBeforeMenu(limitMenuScreen, NudgeMessage, before) {
		t.Error("a menu with no echoed wake counted as delivered")
	}
	if wakeLandedBeforeMenu(inputBoxScreen, "fix the tests", 0) {
		t.Error("no menu, but counted as landed before one")
	}
	earlier := "❯ " + NudgeMessage + "\n\n● Resumed.\n\n────────\n❯ \n────────\n"
	if wakeLandedBeforeMenu(landed, NudgeMessage, echoCount(earlier, NudgeMessage)) {
		t.Error("an echo of an earlier identical wake counted as this wake's delivery")
	}
}

func TestCheckRoleStall_OldGiveUpRearmsFromScreen(t *testing.T) {
	root, _ := livenessFixture(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := stubPanes(t)
	ns := &nudgeStub{screens: map[string]string{}}
	stubResumeSeams(t, ns)
	prevFailed := resumeFailed
	resumeFailed = func() ([]hooks.FailedPane, error) { return nil, nil }
	t.Cleanup(func() { resumeFailed = prevFailed })

	spec := EngineerSpec(root, "demo")
	session, _ := spec.SessionName()
	f.now = time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	old := f.now.Add(-72 * time.Hour)
	if err := hooks.SaveLimitResume("demo-project", hooks.LimitResume{FireAt: old, Scheduled: old, FiredAt: old, GaveUp: true}); err != nil {
		t.Fatal(err)
	}
	f.panes[session] = &paneProbe{Exists: true, Command: "claude", Created: f.now, Content: limitMenuScreen}
	ns.screens[session] = limitMenuScreen
	if err := checkRoleStall(spec, 0, task.EngineerResponsePath(root, "demo", 1), time.Minute); err != nil {
		t.Fatal(err)
	}
	s, ok := hooks.LoadLimitResume("demo-project")
	if !ok || s.GaveUp || !s.Pending() {
		t.Errorf("schedule after an expired give-up = %+v %v, want a fresh pending resume", s, ok)
	}
}

func TestResumeLimitedPanes_KeepsRecordRewrittenByRestop(t *testing.T) {
	root, s, now := limitFixture(t)
	sched, _ := hooks.LoadLimitResume("lp")
	*now = sched.FireAt
	inner := resumeSend
	resumeSend = func(target, msg string) (bool, error) {
		ok, err := inner(target, msg)
		if target == "%1" {
			if err := hooks.RecordFailedPane(hooks.FailedPane{Kind: hooks.AlertUsageLimit, PaneID: "%1",
				Session: "spore-role/lp/t/engineer", Project: "lp", Ts: now.Add(time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
		return ok, err
	}
	resumeLimitedPanes(root)
	if len(s.sent) == 0 {
		t.Fatal("nothing woken")
	}
	recs, err := hooks.FailedPanes()
	if err != nil || len(recs) != 1 || recs[0].PaneID != "%1" || !recs[0].Ts.Equal(now.Add(time.Second)) {
		t.Errorf("records after tick = %+v %v; want the re-stop's fresh record", recs, err)
	}
}
