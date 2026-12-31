package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/versality/spore/internal/hooks"
)

// NudgeMessage is typed into a pane whose last turn ended in an API
// error. Nothing else resumes such a pane: Claude Code does not retry
// the turn, and its Stop hook (the inbox watcher) never ran.
const NudgeMessage = "The API error that stopped your last turn is resolved. Continue the task you were working on; do not repeat work that already finished."

// NudgeResult lists sessions by outcome; Skipped entries carry the
// reason.
type NudgeResult struct {
	Nudged   []string
	Skipped  []string
	Warnings []string
}

// Test seams; the pane seams are shared with the usage-limit resume
// (limitresume.go).
var (
	nudgeAuthStatus  = claudeAuthStatus
	nudgeCredentials = credentialsState
)

// ErrLoggedOut stops a nudge while the host login is still expired:
// every nudged pane would fail again on its next request.
var ErrLoggedOut = errors.New("claude is not logged in on this host: run /login in any Claude Code pane first, then nudge again")

// authStatus is the part of `claude auth status --json` the nudge
// reads. LoginExpiresAt is epoch milliseconds or an RFC 3339 string,
// null for an API key.
type authStatus struct {
	LoggedIn       bool            `json:"loggedIn"`
	LoginExpiresAt json.RawMessage `json:"loginExpiresAt"`
}

// expiry is when the login ends; false for an API key or an unknown
// shape.
func (a authStatus) expiry() (time.Time, bool) {
	raw := strings.TrimSpace(string(a.LoginExpiresAt))
	if raw == "" || raw == "null" {
		return time.Time{}, false
	}
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if ms <= 0 {
			return time.Time{}, false
		}
		return time.UnixMilli(ms), true
	}
	var str string
	if json.Unmarshal(a.LoginExpiresAt, &str) == nil {
		if t, err := time.Parse(time.RFC3339, str); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (a authStatus) expired(now time.Time) bool {
	t, ok := a.expiry()
	return ok && t.Before(now)
}

// authStatusTimeout bounds `claude auth status`: an unattended caller
// (the phone alert oneshot) must not hang on it.
const authStatusTimeout = 30 * time.Second

// claudeAuthStatus asks Claude Code itself; it prints no tokens. ok is
// false when the CLI is missing or its output does not parse (the exit
// code is ignored: logged out may exit non-zero with JSON), and the
// nudge then goes ahead. SPORE_* and WT_* are stripped so nothing
// spore-related starts from it.
func claudeAuthStatus() (authStatus, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), authStatusTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", "auth", "status", "--json")
	cmd.WaitDelay = time.Second
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "SPORE_") && !strings.HasPrefix(kv, "WT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, _ := cmd.Output()
	var st authStatus
	if json.Unmarshal(out, &st) != nil {
		return st, false
	}
	return st, true
}

type credState int

const (
	credsAbsent credState = iota
	credsReadable
	credsUnreadable
)

// credentialsState stats Claude Code's credentials file and opens it
// without reading, so no token is ever touched. The Claude Code
// sandbox masks the file with /dev/null (a character device, size 0),
// and the CLI then reports logged out although the host is logged in.
func credentialsState() credState {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return credsAbsent
		}
		dir = filepath.Join(home, ".claude")
	}
	p := filepath.Join(dir, ".credentials.json")
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return credsAbsent
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return credsUnreadable
	}
	f, err := os.Open(p)
	if err != nil {
		return credsUnreadable
	}
	_ = f.Close()
	return credsReadable
}

// loginCheck reports whether the host is known to be logged out. A
// logged-out status is trusted only when the credentials file is
// absent or readable here: a readable file that reads as logged out is
// the blanked login Claude Code writes on a failed refresh.
func loginCheck() (loggedOut bool, warning string) {
	st, ok := nudgeAuthStatus()
	if !ok {
		return false, ""
	}
	if !st.LoggedIn && nudgeCredentials() == credsUnreadable {
		return false, "login state unknown: the claude credentials file is not readable from here (sandboxed shell?); the nudge goes ahead, so if the panes fail again, run /login and nudge from an unsandboxed shell"
	}
	return !st.LoggedIn || st.expired(time.Now()), ""
}

// Nudge resumes every pane stopped by an API error: first the panes
// the StopFailure hook recorded, then any other spore session whose
// screen shows the error or the usage-limit menu (a pane started
// before the hook was bound). The operator sessions under spore/pilot/
// are never typed into. It refuses (ErrLoggedOut) while `claude auth
// status` reports the host logged out (a dry run only warns). A pane
// stopped on a usage limit
// whose reset is still ahead is skipped unless force: spore resumes it
// after the reset, and a nudge now only hits the limit again.
func Nudge(dryRun, force bool) (NudgeResult, error) {
	var res NudgeResult
	loggedOut, warning := loginCheck()
	if warning != "" {
		res.Warnings = append(res.Warnings, warning)
	}
	if loggedOut {
		if !dryRun {
			return res, ErrLoggedOut
		}
		res.Warnings = append(res.Warnings, "claude reports this host logged out: a real nudge refuses until /login")
	}
	recs, err := resumeFailed()
	if err != nil {
		return res, err
	}
	seen := map[string]bool{}
	for _, r := range recs {
		session, ok := resumeSession(r.PaneID)
		if !ok || (r.Session != "" && session != r.Session) {
			_ = r.Forget()
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s (pane %s gone)", r.Session, r.PaneID))
			continue
		}
		seen[session] = true
		screen, _ := resumeCapture(r.PaneID)
		limited := r.Kind == hooks.AlertUsageLimit || limitMenuShowing(screen)
		if nudgeOne(&res, r.PaneID, session, r.Project, screen, limited, dryRun, force) && !dryRun {
			_ = r.Forget()
		}
	}

	sessions, err := resumeSessions()
	if err != nil {
		return res, err
	}
	for _, s := range sessions {
		if seen[s] || !isAgentSession(s) {
			continue
		}
		pane, err := resumeCapture(s)
		if err != nil {
			continue
		}
		limited := limitMenuShowing(pane)
		if !limited && !stoppedOnAPIError(pane) {
			continue
		}
		nudgeOne(&res, s, s, sessionProject(s), pane, limited, dryRun, force)
	}
	return res, nil
}

// sessionProject is the project segment of a spore session name
// ("spore/<project>/<slug>", "spore-role/<project>/<slug>/<role>").
func sessionProject(session string) string {
	parts := strings.Split(session, "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[1]
}

func nudgeOne(res *NudgeResult, target, session, project, screen string, limited, dryRun, force bool) bool {
	label := session
	if limitMenuShowing(screen) {
		label += " (usage limit menu)"
	}
	if limited && !force {
		now := time.Now()
		if reset, ok := paneResetTime(project, screen, now); ok && reset.After(now) {
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s (usage limit, resets at %s; spore resumes it then, --force to nudge now)",
				session, hooks.FormatResumeTime(reset)))
			return false
		}
	}
	if dryRun {
		res.Nudged = append(res.Nudged, label)
		return true
	}
	_, ok, err := resumePane(target)
	switch {
	case err != nil:
		res.Skipped = append(res.Skipped, fmt.Sprintf("%s (%v)", label, err))
	case !ok:
		res.Skipped = append(res.Skipped, label+" (no input prompt; nudge again shortly)")
	default:
		res.Nudged = append(res.Nudged, label)
	}
	return err == nil && ok
}

func isAgentSession(name string) bool {
	if strings.HasPrefix(name, "spore/pilot/") {
		return false
	}
	return strings.HasPrefix(name, "spore/") || strings.HasPrefix(name, "spore-role/")
}

// stoppedOnAPIError reports whether the last lines above the input box
// show a turn that ended in an API error and is not being retried.
func stoppedOnAPIError(pane string) bool {
	lines := strings.Split(strings.TrimRight(transcriptPart(pane), "\n"), "\n")
	var tail []string
	for i := len(lines) - 1; i >= 0 && len(tail) < 8; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			tail = append(tail, l)
		}
	}
	text := strings.ToLower(strings.Join(tail, "\n"))
	if strings.Contains(text, "retrying in") || strings.Contains(text, "continuing automatically") {
		return false
	}
	return strings.Contains(text, "please run /login") || strings.Contains(text, "api error")
}

func tmuxPaneSession(paneID string) (string, bool) {
	out, err := exec.Command("tmux", "display-message", "-p", "-t", paneID, "#{session_name}").Output()
	if err != nil {
		return "", false
	}
	s := strings.TrimSpace(string(out))
	return s, s != ""
}

func listTmuxSessions() ([]string, error) {
	out, err := exec.Command("tmux", "list-sessions", "-F", "#{session_name}").Output()
	if err != nil {
		return nil, nil
	}
	var names []string
	for _, l := range strings.Split(string(out), "\n") {
		if l != "" {
			names = append(names, l)
		}
	}
	return names, nil
}
