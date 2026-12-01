package fleet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/versality/spore/internal/callbudget"
	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/task"
)

// Seams for the usage-limit resume path. Tests swap them for a fake
// tmux.
var (
	resumeCapture = capturePane
	resumeKey     = func(target, key string) error {
		return callbudget.Command("tmux", "send-keys", "-t", target, key).Run()
	}
	resumeSend     = sendWakeVerified
	resumeSleep    = time.Sleep
	resumeSessions = listTmuxSessions
	resumeSession  = tmuxPaneSession
	resumeFailed   = hooks.FailedPanes
)

// menuDismissSettle is how long the TUI gets to close a menu after
// Escape before the capture that checks the input box is back.
const menuDismissSettle = time.Second

// errMenuStuck reports a limit menu that Escape did not close.
var errMenuStuck = errors.New("usage limit menu did not close on escape")

// errOtherMenu reports a selection menu that is not the limit menu
// (a question or trust prompt): only the operator may answer it.
var errOtherMenu = errors.New("a selection menu other than the usage limit menu is open")

// resumePane resumes one pane stopped by an API error. A usage-limit
// menu is closed with Escape first and the capture must then show the
// real input box; Enter is never pressed while any menu is on screen.
// menu reports whether the limit menu was dismissed; ok is false when
// the pane showed no input prompt (retry later).
func resumePane(target string) (menu, ok bool, err error) {
	pane, err := resumeCapture(target)
	if err == nil && menuOnScreen(pane) {
		if !limitMenuShowing(pane) {
			return false, false, errOtherMenu
		}
		if err := resumeKey(target, "Escape"); err != nil {
			return false, false, fmt.Errorf("tmux send-keys escape: %w", err)
		}
		resumeSleep(menuDismissSettle)
		pane, err = resumeCapture(target)
		if err != nil || menuOnScreen(pane) || !hasInputPrompt(pane) {
			return true, false, errMenuStuck
		}
		menu = true
	}
	ok, err = resumeSend(target, NudgeMessage)
	return menu, ok, err
}

// limitTarget is a pane the resume tick wakes: the tmux target to type
// into, its session, and the failed-pane record to drop on success.
type limitTarget struct {
	target  string
	session string
	rec     *hooks.FailedPane
}

// projectSession reports whether session belongs to project.
func projectSession(project, session string) bool {
	return strings.HasPrefix(session, "spore/"+project+"/") || strings.HasPrefix(session, "spore-role/"+project+"/")
}

// stoppedOnLimit reports whether a pane still sits where a usage limit
// left it: on the limit menu, on an API error that is not being
// retried, or with the limit banner in the last lines above the input
// box and no later turn (an agent reply or an echoed prompt) below it.
// A pane resumed by hand since shows none of these once it works.
func stoppedOnLimit(pane string) bool {
	if limitMenuShowing(pane) || stoppedOnAPIError(pane) {
		return true
	}
	lines := strings.Split(strings.TrimRight(transcriptPart(pane), "\n"), "\n")
	seen := 0
	for i := len(lines) - 1; i >= 0 && seen < 8; i-- {
		l := strings.ToLower(strings.TrimSpace(lines[i]))
		if l == "" {
			continue
		}
		seen++
		if strings.Contains(l, "limit") && strings.Contains(l, "reset") {
			return true
		}
		if strings.HasPrefix(l, "●") || strings.HasPrefix(l, string(inputPromptRune)) {
			return false
		}
	}
	return false
}

// limitTargets lists project's panes stopped on the usage limit: the
// StopFailure records whose pane is still stopped (a record of a pane
// resumed by hand is dropped), then any other project session whose
// screen shows the limit menu (a pane started before the hook was
// bound).
func limitTargets(project string) []limitTarget {
	var out []limitTarget
	seen := map[string]bool{}
	recs, _ := resumeFailed()
	for i := range recs {
		r := recs[i]
		if r.Kind != hooks.AlertUsageLimit || r.Project != project {
			continue
		}
		session, ok := resumeSession(r.PaneID)
		if !ok || (r.Session != "" && session != r.Session) {
			_ = r.Forget()
			continue
		}
		seen[session] = true
		pane, err := resumeCapture(r.PaneID)
		if err != nil {
			continue
		}
		if !stoppedOnLimit(pane) {
			_ = r.Forget()
			continue
		}
		out = append(out, limitTarget{target: r.PaneID, session: session, rec: &r})
	}
	sessions, _ := resumeSessions()
	for _, s := range sessions {
		if seen[s] || !projectSession(project, s) {
			continue
		}
		if pane, err := resumeCapture(s); err == nil && limitMenuShowing(pane) {
			out = append(out, limitTarget{target: s, session: s})
		}
	}
	return out
}

// resumeLimitedPanes is the reconcile tick's half of the usage-limit
// resume: once project's persisted resume is due, the pass that claims
// it wakes every stopped pane. All woken: the resume is kept as spent
// (FiredAt), so a pane that re-stops right after counts as a retry. A
// pane that could not be woken: a retry LimitRetryEvery out. Past
// LimitRetryMax the incident is marked given up and the coordinator
// told. A StopFailure that re-armed the resume while the pass ran wins
// over the pass's own update.
func resumeLimitedPanes(projectRoot string) {
	project, err := task.ProjectName(projectRoot)
	if err != nil {
		return
	}
	now := nowFunc()
	s, ok, err := hooks.ClaimLimitResume(project, now)
	if err != nil || !ok {
		return
	}
	next := s
	next.Firing = false
	if s.Retries >= hooks.LimitRetryMax {
		next.GaveUp, next.FiredAt = true, now
		if ok, _ := hooks.ReplaceLimitResume(project, s, next); ok {
			giveUpLimitResume(projectRoot, "panes re-stopped after every resume")
			task.RecordEvent(projectRoot, events.Event{Kind: events.LimitResumeFired, Detail: "gave up",
				Fields: map[string]string{"retries": strconv.Itoa(s.Retries)}})
		}
		return
	}
	var resumed, failed []string
	for _, t := range limitTargets(project) {
		menu, ok, err := resumePane(t.target)
		switch {
		case err != nil:
			failed = append(failed, fmt.Sprintf("%s (%v)", t.session, err))
		case !ok:
			failed = append(failed, t.session+" (no input prompt)")
		default:
			label := t.session
			if menu {
				label += " (usage limit menu dismissed)"
			}
			resumed = append(resumed, label)
			if t.rec != nil {
				_ = t.rec.Forget()
			}
		}
	}
	fields := map[string]string{"resumed": strconv.Itoa(len(resumed)), "failed": strconv.Itoa(len(failed))}
	if len(resumed) > 0 {
		fields["panes"] = strings.Join(resumed, ", ")
	}
	if len(failed) > 0 {
		fields["stuck"] = strings.Join(failed, ", ")
	}
	if !s.ResetAt.IsZero() {
		fields["reset"] = s.ResetAt.UTC().Format(time.RFC3339)
	}
	detail := "resumed"
	switch {
	case len(failed) == 0:
		next.FiredAt = now
	case s.Retries+1 >= hooks.LimitRetryMax:
		next.GaveUp, next.FiredAt = true, now
		detail = "gave up"
	default:
		next.Retries++
		next.FireAt = now.Add(hooks.LimitRetryEvery)
		detail = "retry"
		fields["next"] = next.FireAt.UTC().Format(time.RFC3339)
	}
	replaced, err := hooks.ReplaceLimitResume(project, s, next)
	switch {
	case err != nil:
		fields["err"] = err.Error()
	case !replaced:
		detail += "; re-armed by a re-stopped pane"
	case detail == "gave up":
		giveUpLimitResume(projectRoot, "still stopped: "+strings.Join(failed, ", "))
	}
	task.RecordEvent(projectRoot, events.Event{Kind: events.LimitResumeFired, Detail: detail, Fields: fields})
}

func giveUpLimitResume(projectRoot, why string) {
	notifyRoleLoop(projectRoot, fmt.Sprintf("usage-limit resume gave up after %d tries; %s. Run `spore fleet nudge` once the limit clears.",
		hooks.LimitRetryMax, why))
}

// paneResetTime is when the usage limit that stopped a pane resets:
// the project's recorded reset for a pending incident or one still
// ahead (the hook parsed it from a fresh banner), else the banner
// still on the pane's screen.
// ok is false when neither knows.
func paneResetTime(project, screen string, now time.Time) (time.Time, bool) {
	if s, ok := hooks.LoadLimitResume(project); ok && !s.ResetAt.IsZero() && (s.Pending() || s.ResetAt.After(now)) {
		return s.ResetAt, true
	}
	return hooks.ParseScreenResetTime(lastResetLine(screen), now)
}

// lastResetLine is the last screen line that names the limit and a
// parsable reset time, so an older banner higher in the transcript
// does not win, a menu option such as "Stop and wait for limit to
// reset" is passed over, and agent output like "the cache resets at
// 23:00" is not read as the limit's reset. "" when no line has one.
func lastResetLine(screen string) string {
	lines := strings.Split(screen, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.Contains(strings.ToLower(lines[i]), "limit") {
			continue
		}
		if _, ok := hooks.ParseScreenResetTime(lines[i], time.Now()); ok {
			return lines[i]
		}
	}
	return ""
}

// liveLimitRecord returns session's usage-limit record from the
// StopFailure hook, if any.
func liveLimitRecord(session string) (hooks.FailedPane, bool) {
	recs, _ := resumeFailed()
	for _, r := range recs {
		if r.Kind == hooks.AlertUsageLimit && r.Session == session {
			return r, true
		}
	}
	return hooks.FailedPane{}, false
}

// checkRoleLimit is the stall detector's usage-limit branch. A role
// pane on the limit menu, or with a live limit record and a screen
// still stopped, is waiting, not stalled: the coordinator is told once
// per reset "waiting for usage limit, resets at X" and no stall notice
// follows. A record whose pane works again is dropped and the stall
// check runs as usual. A pane the hook missed gets a resume from its
// screen; a given-up incident is not re-armed. Once the project's
// resume is due the pane goes through resumePane. handled is false
// when the pane is not on a usage limit.
func checkRoleLimit(spec RoleSpawnSpec, round int, session, screen string) (bool, error) {
	if !limitMenuShowing(screen) {
		rec, has := liveLimitRecord(session)
		if !has {
			return false, nil
		}
		if !stoppedOnLimit(screen) {
			_ = rec.Forget()
			return false, nil
		}
	}
	project, err := task.ProjectName(spec.ProjectRoot)
	if err != nil {
		return true, err
	}
	now := nowFunc()
	sched, has := hooks.LoadLimitResume(project)
	if !has || (!sched.Pending() && !sched.GiveUpHeld(now)) {
		if sched, err = hooks.ScheduleLimitResumeFromScreen(project, lastResetLine(screen), now); err != nil {
			return true, err
		}
	}
	if sched.GaveUp {
		return true, nil
	}
	if now.Before(sched.FireAt) {
		reset, known := paneResetTime(project, screen, now)
		at := "an unknown time"
		var stamp int64
		if known {
			stamp = reset.Unix()
			if reset.After(now) {
				at = hooks.FormatResumeTime(reset)
			}
		}
		stateDir := filepath.Join(task.RoleTaskDir(spec.ProjectRoot, spec.Slug), "state")
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			return true, err
		}
		created, err := createMarkerExcl(filepath.Join(stateDir, fmt.Sprintf("limit-wait-%s-r%d-%d", roleKey(spec), round, stamp)))
		if err != nil {
			return true, err
		}
		if created {
			notifyRoleLoop(spec.ProjectRoot, fmt.Sprintf("%s: %s waiting for usage limit, resets at %s; spore resumes it at about %s (pane %s)",
				spec.Slug, roleKey(spec), at, hooks.FormatResumeTime(sched.FireAt), session))
		}
		return true, nil
	}
	resumeLimitedPanes(spec.ProjectRoot)
	return true, nil
}
