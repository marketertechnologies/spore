package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	// A reset banner names an IANA zone ("resets 1am (Europe/Oslo)");
	// a host or systemd unit without zoneinfo must still resolve it.
	_ "time/tzdata"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/task"
)

// LimitRetryEvery is the resume cadence when the banner gives no
// parsable reset time, and after a resume that left panes stopped.
const LimitRetryEvery = 30 * time.Minute

// LimitRetryMax bounds the retries of one incident: past it the
// schedule is dropped and the operator resumes by hand.
const LimitRetryMax = 48

// resetSlack lets a date-less reset time slightly in the past still
// count as today's instead of rolling to tomorrow.
const resetSlack = 2 * time.Hour

// LimitResume is a project's usage-limit resume state, persisted so a
// coordinator respawn or a reconcile pass in a new process fires it.
// ResetAt is zero when the banner had no parsable reset time. It is
// pending until FiredAt or GaveUp is set; the spent record is kept so
// a pane that re-stops right after its wake counts as a retry of the
// same incident instead of starting a fresh one. Firing is set while a
// reconcile pass is waking panes.
type LimitResume struct {
	ResetAt   time.Time `json:"reset_at,omitzero"`
	FireAt    time.Time `json:"fire_at"`
	Retries   int       `json:"retries,omitempty"`
	Scheduled time.Time `json:"scheduled"`
	Firing    bool      `json:"firing,omitempty"`
	FiredAt   time.Time `json:"fired_at,omitzero"`
	GaveUp    bool      `json:"gave_up,omitempty"`
}

func (s LimitResume) Pending() bool {
	return s.FiredAt.IsZero() && !s.GaveUp
}

// GiveUpHeld reports whether a given-up incident still blocks a new
// resume at now (see limitGiveUpHold).
func (s LimitResume) GiveUpHeld(now time.Time) bool {
	return s.GaveUp && now.Sub(s.FiredAt) < limitGiveUpHold
}

// limitRestopWindow is how long after a resume fired a new limit report
// still counts as that resume failing (a retry of the same incident).
const limitRestopWindow = 15 * time.Minute

// limitGiveUpHold is how long a given-up incident stays given up: a
// report without a new future reset in that time does not re-arm it.
const limitGiveUpHold = 24 * time.Hour

// limitJitter spreads resumes over a few minutes past the reset so
// every pane on the host does not hit the API in the same second.
var limitJitter = func() time.Duration {
	return time.Minute + rand.N(4*time.Minute)
}

var (
	resetClockRe = regexp.MustCompile(`(?i)\b(\d{1,2})(?::(\d{2}))?\s*(am|pm)\b|\b(\d{1,2}):(\d{2})\b`)
	resetDateRe  = regexp.MustCompile(`(?i)\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?\s+(\d{1,2})\b`)
	resetZoneRe  = regexp.MustCompile(`\(([A-Za-z_+\-/0-9]+)\)`)
)

var months = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March, "apr": time.April,
	"may": time.May, "jun": time.June, "jul": time.July, "aug": time.August,
	"sep": time.September, "oct": time.October, "nov": time.November, "dec": time.December,
}

// ParseResetTime turns the reset clause of a limit banner ("resets
// 1am (UTC)", "resets Dec 3, 2:15pm (Europe/Oslo)", "resets 14:00")
// into an absolute time. Without a zone the host's local zone is used;
// without a date the next occurrence of the clock time (allowing
// resetSlack in the past) is taken. A zone that does not load fails
// the parse: guessing it could resume hours early or late.
func ParseResetTime(text string, now time.Time) (time.Time, bool) {
	return parseResetTime(text, now, false)
}

// ParseScreenResetTime is ParseResetTime for a banner read off a pane's
// screen, which may be hours old: a date-less clock time resolves to
// its occurrence nearest now, past or future. Limit windows are hours
// long, so a "resets 1am" still on screen at 04:00 is this morning's
// reset, not tomorrow's.
func ParseScreenResetTime(text string, now time.Time) (time.Time, bool) {
	return parseResetTime(text, now, true)
}

func parseResetTime(text string, now time.Time, nearest bool) (time.Time, bool) {
	clause := resetTime(text)
	if clause == "" {
		return time.Time{}, false
	}
	loc := now.Location()
	if m := resetZoneRe.FindStringSubmatch(clause); m != nil {
		l, err := time.LoadLocation(m[1])
		if err != nil {
			return time.Time{}, false
		}
		loc = l
		clause = strings.Replace(clause, m[0], " ", 1)
	}
	var month time.Month
	day := 0
	if m := resetDateRe.FindStringSubmatchIndex(clause); m != nil {
		month = months[strings.ToLower(clause[m[2]:m[3]])]
		day, _ = strconv.Atoi(clause[m[4]:m[5]])
		clause = clause[:m[0]] + " " + clause[m[1]:]
	}
	c := resetClockRe.FindStringSubmatch(clause)
	if c == nil {
		return time.Time{}, false
	}
	var hour, minute int
	if c[3] != "" {
		hour, _ = strconv.Atoi(c[1])
		if c[2] != "" {
			minute, _ = strconv.Atoi(c[2])
		}
		if hour < 1 || hour > 12 {
			return time.Time{}, false
		}
		hour %= 12
		if strings.EqualFold(c[3], "pm") {
			hour += 12
		}
	} else {
		hour, _ = strconv.Atoi(c[4])
		minute, _ = strconv.Atoi(c[5])
		if hour > 23 {
			return time.Time{}, false
		}
	}
	if minute > 59 {
		return time.Time{}, false
	}
	base := now.In(loc)
	if day > 0 {
		t := time.Date(base.Year(), month, day, hour, minute, 0, 0, loc)
		if t.Day() != day {
			return time.Time{}, false
		}
		if t.Before(now.Add(-24 * time.Hour)) {
			t = t.AddDate(1, 0, 0)
		}
		return t, true
	}
	t := time.Date(base.Year(), base.Month(), base.Day(), hour, minute, 0, 0, loc)
	if nearest {
		for _, c := range []time.Time{t.AddDate(0, 0, -1), t.AddDate(0, 0, 1)} {
			if c.Sub(now).Abs() < t.Sub(now).Abs() {
				t = c
			}
		}
		return t, true
	}
	if t.Before(now.Add(-resetSlack)) {
		t = t.AddDate(0, 0, 1)
	}
	return t, true
}

// limitResumePath is <coordinator state dir>/<project>/limit-resume.json.
func limitResumePath(project string) (string, error) {
	if project == "" || strings.ContainsAny(project, `/\`) || project == "." || project == ".." {
		return "", fmt.Errorf("limit resume: bad project name %q", project)
	}
	root, err := task.CoordinatorStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, project, "limit-resume.json"), nil
}

// LoadLimitResume returns project's resume state, if any.
func LoadLimitResume(project string) (LimitResume, bool) {
	s, ok, err := ReadLimitResume(project)
	return s, ok && err == nil
}

// ReadLimitResume is LoadLimitResume with a file that cannot be read
// or decoded reported instead of read as no state.
func ReadLimitResume(project string) (LimitResume, bool, error) {
	path, err := limitResumePath(project)
	if err != nil {
		return LimitResume{}, false, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return LimitResume{}, false, nil
	}
	if err != nil {
		return LimitResume{}, false, err
	}
	var s LimitResume
	if err := json.Unmarshal(b, &s); err != nil {
		return LimitResume{}, false, fmt.Errorf("limit resume: %w", err)
	}
	if s.FireAt.IsZero() {
		return LimitResume{}, false, errors.New("limit resume: no fire time")
	}
	return s, true, nil
}

// SaveLimitResume writes project's pending resume atomically.
func SaveLimitResume(project string, s LimitResume) error {
	path, err := limitResumePath(project)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// lockLimitResume serialises every read-modify-write of project's
// schedule: the StopFailure hook of a pane woken by the reconcile tick
// re-arms it while that tick is still running.
func lockLimitResume(project string) (func(), error) {
	path, err := limitResumePath(project)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// ScheduleLimitResume records that project's panes stopped on a usage
// limit whose banner (from the StopFailure hook) reads text, and
// returns the resume state it left.
func ScheduleLimitResume(project, text string, now time.Time) (LimitResume, error) {
	reset, ok := ParseResetTime(text, now)
	return scheduleLimitResume(project, reset, ok, now)
}

// ScheduleLimitResumeFromScreen is ScheduleLimitResume for a banner
// line read off a pane's screen (see ParseScreenResetTime).
func ScheduleLimitResumeFromScreen(project, line string, now time.Time) (LimitResume, error) {
	reset, ok := ParseScreenResetTime(line, now)
	return scheduleLimitResume(project, reset, ok, now)
}

// scheduleLimitResume arms a resume. Every stopped pane reports the
// same incident, so a pending resume still ahead for the same reset
// (or, for an unparsed banner, any pending resume still ahead) is kept
// as is: re-jittering it on each report would push it later. A report
// while a pass is firing, or soon after one fired, or once the pending
// resume came due, is a pane that re-stopped after its wake: it arms a
// retry LimitRetryEvery out and counts against LimitRetryMax, unless
// the banner names a new reset still ahead. A given-up incident stays
// given up for limitGiveUpHold unless such a new reset arrives.
func scheduleLimitResume(project string, reset time.Time, ok bool, now time.Time) (LimitResume, error) {
	unlock, err := lockLimitResume(project)
	if err != nil {
		return LimitResume{}, err
	}
	defer unlock()
	cur, has := LoadLimitResume(project)
	newReset := ok && reset.After(now) && (!has || !cur.ResetAt.Equal(reset))
	if has && !newReset {
		if cur.GiveUpHeld(now) {
			return cur, nil
		}
		if cur.Pending() && !cur.Firing && cur.FireAt.After(now) {
			return cur, nil
		}
	}
	restop := has && !newReset && (cur.Firing ||
		(cur.Pending() && !cur.FireAt.After(now)) ||
		(!cur.GaveUp && !cur.FiredAt.IsZero() && now.Sub(cur.FiredAt) < limitRestopWindow))
	s := LimitResume{Scheduled: now}
	source := "reset"
	switch {
	case restop:
		s.ResetAt = cur.ResetAt
		s.FireAt = now.Add(LimitRetryEvery)
		s.Retries = cur.Retries + 1
		source = "retry"
	case ok:
		s.ResetAt = reset
		s.FireAt = reset.Add(limitJitter())
		if !s.FireAt.After(now) {
			// A screen read after the reset: resume soon.
			s.FireAt = now.Add(limitJitter())
		}
	default:
		s.FireAt = now.Add(LimitRetryEvery)
		source = "retry"
	}
	if err := SaveLimitResume(project, s); err != nil {
		return LimitResume{}, err
	}
	fields := map[string]string{"fire_at": s.FireAt.UTC().Format(time.RFC3339), "source": source}
	if !s.ResetAt.IsZero() {
		fields["reset"] = s.ResetAt.UTC().Format(time.RFC3339)
	}
	if s.Retries > 0 {
		fields["retries"] = strconv.Itoa(s.Retries)
	}
	events.Record(project, events.Event{Kind: events.LimitResumeSched, Detail: source, Fields: fields})
	return s, nil
}

// ClaimLimitResume hands project's due resume to one reconcile pass:
// under the lock it marks the resume firing and moves FireAt a retry
// out, so a concurrent pass sees nothing due and a pass that dies
// mid-fire is retried later. ok is false when nothing is due.
func ClaimLimitResume(project string, now time.Time) (LimitResume, bool, error) {
	if s, has := LoadLimitResume(project); !has || !s.Pending() || s.FireAt.After(now) {
		return LimitResume{}, false, nil
	}
	unlock, err := lockLimitResume(project)
	if err != nil {
		return LimitResume{}, false, err
	}
	defer unlock()
	s, has := LoadLimitResume(project)
	if !has || !s.Pending() || s.FireAt.After(now) {
		return LimitResume{}, false, nil
	}
	s.Firing = true
	s.FireAt = now.Add(LimitRetryEvery)
	if err := SaveLimitResume(project, s); err != nil {
		return LimitResume{}, false, err
	}
	return s, true, nil
}

// ReplaceLimitResume swaps project's resume state for next, but only
// while the file still holds the state the caller loaded (same
// Scheduled stamp). false means a StopFailure re-armed it meanwhile,
// and that newer state is kept.
func ReplaceLimitResume(project string, loaded, next LimitResume) (bool, error) {
	unlock, err := lockLimitResume(project)
	if err != nil {
		return false, err
	}
	defer unlock()
	if cur, has := LoadLimitResume(project); has && !cur.Scheduled.Equal(loaded.Scheduled) {
		return false, nil
	}
	return true, SaveLimitResume(project, next)
}

// FormatResumeTime renders t for operator text in the host's zone.
func FormatResumeTime(t time.Time) string {
	return t.Local().Format("Jan 2 15:04 MST")
}
