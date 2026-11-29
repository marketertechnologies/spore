package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/events"
)

func TestParseResetTime(t *testing.T) {
	utc := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	now := utc("2026-11-29T00:30:00Z")
	cases := []struct {
		text string
		now  time.Time
		want string
	}{
		{"You've hit your limit · resets 1am (UTC)", now, "2026-11-29T01:00:00Z"},
		{"Claude usage limit reached. Your limit will reset at 5am (UTC).", now, "2026-11-29T05:00:00Z"},
		{"resets 2:15pm (Europe/Oslo)", now, "2026-11-29T13:15:00Z"},
		{"limit resets 14:00", now, "2026-11-29T14:00:00Z"},
		{"resets 12am (UTC)", utc("2026-11-29T20:00:00Z"), "2026-11-30T00:00:00Z"},
		{"resets 12pm (UTC)", now, "2026-11-29T12:00:00Z"},
		// Read off a screen an hour after the reset: still today's.
		{"resets 1am (UTC)", utc("2026-11-29T02:00:00Z"), "2026-11-29T01:00:00Z"},
		// Well past it: tomorrow's.
		{"resets 1am (UTC)", utc("2026-11-29T05:00:00Z"), "2026-11-30T01:00:00Z"},
		{"resets Dec 3, 1am (UTC)", now, "2026-12-03T01:00:00Z"},
		{"resets Dec 3 at 9:30pm (America/New_York)", now, "2026-12-04T02:30:00Z"},
		{"resets Jan 2, 9am (UTC)", now, "2027-01-02T09:00:00Z"},
	}
	for _, c := range cases {
		got, ok := ParseResetTime(c.text, c.now)
		if !ok || !got.Equal(utc(c.want)) {
			t.Errorf("ParseResetTime(%q) = %v %v, want %s", c.text, got.UTC(), ok, c.want)
		}
	}
	for _, bad := range []string{
		"API Error: Server is temporarily limiting requests (not your usage limit)",
		"resets soon",
		"resets 13pm (UTC)",
		"resets 25:00",
		"resets 1am (Mars/Olympus)",
		"resets Feb 30, 1am (UTC)",
		"",
	} {
		if got, ok := ParseResetTime(bad, now); ok {
			t.Errorf("ParseResetTime(%q) = %v, want failure", bad, got)
		}
	}
}

func TestParseResetTimeLocalZone(t *testing.T) {
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 29, 8, 0, 0, 0, oslo)
	got, ok := ParseResetTime("resets 3pm", now)
	if !ok || !got.Equal(time.Date(2026, 11, 29, 15, 0, 0, 0, oslo)) {
		t.Errorf("got %v %v", got, ok)
	}
}

func stubJitter(t *testing.T, d time.Duration) {
	t.Helper()
	prev := limitJitter
	limitJitter = func() time.Duration { return d }
	t.Cleanup(func() { limitJitter = prev })
}

func scheduledEvents(t *testing.T, project string) []events.Event {
	t.Helper()
	all, err := events.Read(project, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var out []events.Event
	for _, e := range all {
		if e.Kind == events.LimitResumeSched {
			out = append(out, e)
		}
	}
	return out
}

func TestScheduleLimitResume_PersistsAndDedupes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	coord := t.TempDir()
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", coord)
	stubJitter(t, 3*time.Minute)
	now := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)

	s, err := ScheduleLimitResume("proj", "resets 1am (UTC)", now)
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	if !s.ResetAt.Equal(reset) || !s.FireAt.Equal(reset.Add(3*time.Minute)) {
		t.Fatalf("schedule = %+v", s)
	}
	if _, err := os.Stat(filepath.Join(coord, "proj", "limit-resume.json")); err != nil {
		t.Fatalf("schedule not under the coordinator state dir: %v", err)
	}
	// A respawned coordinator or a new reconcile process reads it back.
	got, ok := LoadLimitResume("proj")
	if !ok || !got.FireAt.Equal(s.FireAt) || !got.ResetAt.Equal(reset) {
		t.Fatalf("load = %+v %v", got, ok)
	}

	// The other stopped panes report the same incident: no re-jitter.
	stubJitter(t, 4*time.Minute)
	again, _ := ScheduleLimitResume("proj", "resets 1am (UTC)", now.Add(time.Second))
	if !again.FireAt.Equal(s.FireAt) {
		t.Errorf("same reset re-jittered: %v -> %v", s.FireAt, again.FireAt)
	}
	if n := len(scheduledEvents(t, "proj")); n != 1 {
		t.Errorf("scheduled events = %d, want 1", n)
	}

	// A new reset time replaces it.
	later, _ := ScheduleLimitResume("proj", "resets 6am (UTC)", now.Add(2*time.Hour))
	if !later.ResetAt.Equal(time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)) {
		t.Errorf("new reset not taken: %+v", later)
	}
}

func TestScheduleLimitResume_UnparsedFallsBackToRetry(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	now := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	s, err := ScheduleLimitResume("proj", "API Error: Server is temporarily limiting requests", now)
	if err != nil {
		t.Fatal(err)
	}
	if !s.ResetAt.IsZero() || !s.FireAt.Equal(now.Add(LimitRetryEvery)) {
		t.Fatalf("schedule = %+v", s)
	}
	// A second unparsed report keeps the pending retry.
	again, _ := ScheduleLimitResume("proj", "no time here", now.Add(10*time.Minute))
	if !again.FireAt.Equal(s.FireAt) {
		t.Errorf("pending retry moved: %v -> %v", s.FireAt, again.FireAt)
	}
	evs := scheduledEvents(t, "proj")
	if len(evs) != 1 || evs[0].Fields["source"] != "retry" {
		t.Errorf("events = %+v", evs)
	}
}

func TestLimitJitterBounds(t *testing.T) {
	for range 200 {
		if d := limitJitter(); d < time.Minute || d >= 5*time.Minute {
			t.Fatalf("jitter %v outside [1m, 5m)", d)
		}
	}
}

// A pane re-stopping after its resume came due arms a fresh retry,
// even for the same reset text, instead of keeping the spent schedule.
func TestScheduleLimitResume_DueScheduleArmsFreshRetry(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	stubJitter(t, 3*time.Minute)
	now := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	first, err := ScheduleLimitResume("proj", "resets 1am (UTC)", now)
	if err != nil {
		t.Fatal(err)
	}
	later := first.FireAt.Add(time.Minute)
	again, err := ScheduleLimitResume("proj", "resets 1am (UTC)", later)
	if err != nil {
		t.Fatal(err)
	}
	if !again.FireAt.Equal(later.Add(LimitRetryEvery)) || again.Retries != 1 || again.Scheduled.Equal(first.Scheduled) {
		t.Errorf("re-stop after due = %+v; want a fresh retry", again)
	}
}

func TestReplaceLimitResume_OnlyReplacesWhatWasLoaded(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	now := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	loaded, _ := ScheduleLimitResume("proj", "no time", now)
	newer, _ := ScheduleLimitResume("proj", "no time", loaded.FireAt.Add(time.Second))
	spent := loaded
	spent.FiredAt = now
	if ok, err := ReplaceLimitResume("proj", loaded, spent); ok || err != nil {
		t.Fatalf("replace of a stale load = %v %v", ok, err)
	}
	if cur, ok := LoadLimitResume("proj"); !ok || !cur.Scheduled.Equal(newer.Scheduled) || !cur.Pending() {
		t.Fatalf("newer schedule lost: %+v %v", cur, ok)
	}
	spent = newer
	spent.FiredAt = now
	if ok, _ := ReplaceLimitResume("proj", newer, spent); !ok {
		t.Fatal("replace of the current load refused")
	}
	if cur, ok := LoadLimitResume("proj"); !ok || cur.Pending() {
		t.Errorf("not marked spent: %+v %v", cur, ok)
	}
}

// C1.1: the retry count survives a pass that woke every pane, so a pane
// refused again each time ends in a give-up, and a give-up holds until
// a new future reset arrives.
func TestScheduleLimitResume_RetriesCarryAcrossSpentAndGiveUpHolds(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	now := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	s, _ := ScheduleLimitResume("proj", "no time", now)
	s.FiredAt = s.FireAt
	if err := SaveLimitResume("proj", s); err != nil {
		t.Fatal(err)
	}
	again, _ := ScheduleLimitResume("proj", "no time", s.FiredAt.Add(5*time.Second))
	if again.Retries != 1 || !again.Pending() {
		t.Fatalf("re-stop right after a spent resume = %+v; want retry 1", again)
	}

	// Long after a spent resume, a report is a new incident.
	again.FiredAt = again.FireAt
	_ = SaveLimitResume("proj", again)
	fresh, _ := ScheduleLimitResume("proj", "no time", again.FiredAt.Add(time.Hour))
	if fresh.Retries != 0 {
		t.Errorf("report an hour after a spent resume = %+v; want a fresh incident", fresh)
	}

	gave := fresh
	gave.GaveUp, gave.FiredAt = true, fresh.FireAt
	_ = SaveLimitResume("proj", gave)
	held, _ := ScheduleLimitResume("proj", "no time", gave.FiredAt.Add(time.Hour))
	if !held.GaveUp {
		t.Errorf("report after a give-up re-armed it: %+v", held)
	}
	newer, _ := ScheduleLimitResume("proj", "resets 11pm (UTC)", gave.FiredAt.Add(time.Hour))
	if newer.GaveUp || newer.Retries != 0 || newer.ResetAt.IsZero() {
		t.Errorf("new future reset after a give-up = %+v; want a fresh incident", newer)
	}
}

// C1.4: only one of two concurrent passes gets the due resume.
func TestClaimLimitResume_OnlyOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	now := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC)
	s, _ := ScheduleLimitResume("proj", "no time", now)
	if _, ok, _ := ClaimLimitResume("proj", now); ok {
		t.Fatal("claimed before due")
	}
	c, ok, err := ClaimLimitResume("proj", s.FireAt)
	if !ok || err != nil || !c.Firing || !c.FireAt.After(s.FireAt) {
		t.Fatalf("first claim = %+v %v %v", c, ok, err)
	}
	if _, ok, _ := ClaimLimitResume("proj", s.FireAt); ok {
		t.Error("second pass claimed the same resume")
	}
}

// C1.2: a banner read off a screen resolves to its nearest occurrence.
func TestParseScreenResetTime(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 11, 29, h, m, 0, 0, time.UTC) }
	for _, c := range []struct {
		now  time.Time
		want time.Time
	}{
		{at(4, 0), at(1, 0)},
		{at(0, 30), at(1, 0)},
		{at(22, 0), at(1, 0).AddDate(0, 0, 1)},
	} {
		got, ok := ParseScreenResetTime("resets 1am (UTC)", c.now)
		if !ok || !got.Equal(c.want) {
			t.Errorf("at %v: %v %v, want %v", c.now, got, ok, c.want)
		}
	}
}

// C1.6: a resume that was not saved is not promised in the alert.
func TestStopFailure_UnsavedResumeIsNotPromised(t *testing.T) {
	env := setupAlerts(t, "proj")
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", filepath.Join(blocker, "sub"))
	_ = StopFailure(StopFailureInput{Error: "rate_limit", LastAssistantMessage: limitBanner})
	if len(*env.shown) != 1 || strings.Contains((*env.shown)[0], "spore resumes") || !strings.Contains((*env.shown)[0], "No resume scheduled") {
		t.Errorf("operator display: %v", *env.shown)
	}
}

func TestClaimLimitResume_NoScheduleLeavesNoState(t *testing.T) {
	coord := t.TempDir()
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", coord)
	if _, ok, err := ClaimLimitResume("quiet", time.Now()); ok || err != nil {
		t.Fatalf("claim = %v %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(coord, "quiet")); !os.IsNotExist(err) {
		t.Errorf("state dir created for a project with no schedule: %v", err)
	}
}

func TestGiveUpHeld_ExpiresAfterHold(t *testing.T) {
	now := time.Now()
	s := LimitResume{GaveUp: true, FiredAt: now.Add(-time.Hour)}
	if !s.GiveUpHeld(now) || s.GiveUpHeld(now.Add(limitGiveUpHold)) {
		t.Errorf("give-up hold: %+v", s)
	}
}
