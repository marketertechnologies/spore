package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/hooks"
)

type nudgeStub struct {
	panes    map[string]string
	sessions []string
	screens  map[string]string
	sent     []string
	noPrompt map[string]bool

	auth      authStatus
	noAuth    bool
	loggedOut bool
	creds     credState
}

func stubNudge(t *testing.T, s *nudgeStub) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	prevP, prevS, prevC, prevSend, prevA, prevCr := nudgePaneSession, nudgeSessions, nudgeCapture, nudgeSend, nudgeAuthStatus, nudgeCredentials
	nudgeAuthStatus = func() (authStatus, bool) { return s.auth, !s.noAuth }
	nudgeCredentials = func() credState { return s.creds }
	if !s.noAuth && s.auth.LoginExpiresAt == nil && !s.loggedOut {
		s.auth.LoggedIn = true
	}
	nudgePaneSession = func(id string) (string, bool) { v, ok := s.panes[id]; return v, ok }
	nudgeSessions = func() ([]string, error) { return s.sessions, nil }
	nudgeCapture = func(name string) (string, error) {
		if v, ok := s.screens[name]; ok {
			return v, nil
		}
		return "", errors.New("no such session")
	}
	nudgeSend = func(target, msg string) (bool, error) {
		if s.noPrompt[target] {
			return false, nil
		}
		s.sent = append(s.sent, target+": "+msg)
		return true, nil
	}
	t.Cleanup(func() {
		nudgePaneSession, nudgeSessions, nudgeCapture, nudgeSend, nudgeAuthStatus, nudgeCredentials = prevP, prevS, prevC, prevSend, prevA, prevCr
	})
}

func record(t *testing.T, id, session string) {
	t.Helper()
	err := hooks.RecordFailedPane(hooks.FailedPane{Kind: hooks.AlertLogin, PaneID: id, Session: session, Project: "p", Ts: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
}

const idleScreen = "previous output\n\n────────\n❯ \n────────\n  status line"

func loggedOutScreen() string {
	return "earlier work\n  Login expired \u00b7 Please run /login\n\n────────\n❯ \n────────\n  status line"
}

// P1.3: after one /login, a single command resumes every stopped pane:
// recorded panes, plus panes without the hook whose screen shows the
// error. Healthy panes, panes still retrying and the operator's pilot
// session are left alone.
func TestNudge_ResumesEveryStoppedPane(t *testing.T) {
	s := &nudgeStub{
		panes: map[string]string{"%1": "spore/p/coordinator", "%2": "spore-role/p/t/engineer"},
		sessions: []string{
			"spore/p/coordinator", "spore-role/p/t/engineer", "spore/p/w1", "spore/p/healthy",
			"spore/p/retrying", "spore/pilot/op", "other",
		},
		screens: map[string]string{
			"spore/p/w1":       loggedOutScreen(),
			"spore/p/healthy":  idleScreen,
			"spore/p/retrying": "  API Error: 401 OAuth token has expired \u00b7 Retrying in 17s\n────────\n❯ \n────────",
			"spore/pilot/op":   loggedOutScreen(),
			"other":            loggedOutScreen(),
		},
	}
	stubNudge(t, s)
	record(t, "%1", "spore/p/coordinator")
	record(t, "%2", "spore-role/p/t/engineer")
	record(t, "%9", "spore/p/gone")

	res, err := Nudge(false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"spore/p/coordinator", "spore-role/p/t/engineer", "spore/p/w1"}
	if strings.Join(res.Nudged, ",") != strings.Join(want, ",") {
		t.Errorf("nudged %v, want %v", res.Nudged, want)
	}
	if len(s.sent) != 3 || !strings.HasPrefix(s.sent[0], "%1: ") || !strings.HasPrefix(s.sent[2], "spore/p/w1: ") {
		t.Errorf("sent: %v", s.sent)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "gone") {
		t.Errorf("skipped: %v", res.Skipped)
	}
	left, err := hooks.FailedPanes()
	if err != nil || len(left) != 0 {
		t.Errorf("records left after nudge: %+v %v", left, err)
	}
}

func TestNudge_KeepsRecordWhenPaneHasNoPrompt(t *testing.T) {
	s := &nudgeStub{panes: map[string]string{"%1": "spore/p/w1"}, noPrompt: map[string]bool{"%1": true}}
	stubNudge(t, s)
	record(t, "%1", "spore/p/w1")
	res, err := Nudge(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nudged) != 0 || len(res.Skipped) != 1 {
		t.Errorf("result: %+v", res)
	}
	if left, _ := hooks.FailedPanes(); len(left) != 1 {
		t.Errorf("record dropped although the nudge was not delivered: %+v", left)
	}
}

func TestNudge_DryRunSendsNothing(t *testing.T) {
	s := &nudgeStub{panes: map[string]string{"%1": "spore/p/w1"}}
	stubNudge(t, s)
	record(t, "%1", "spore/p/w1")
	res, err := Nudge(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nudged) != 1 || len(s.sent) != 0 {
		t.Errorf("dry run: %+v sent=%v", res, s.sent)
	}
	if left, _ := hooks.FailedPanes(); len(left) != 1 {
		t.Error("dry run dropped the record")
	}
}

// Nudging while the host is still logged out would only fail every
// pane again: refuse, and keep the records for the real nudge.
func TestNudge_RefusesWhileLoggedOut(t *testing.T) {
	for name, s := range map[string]*nudgeStub{
		"logged out":          {loggedOut: true},
		"blanked credentials": {loggedOut: true, creds: credsReadable},
		"expired ms":          {auth: authStatus{LoggedIn: true, LoginExpiresAt: []byte("1000")}},
		"expired ts":          {auth: authStatus{LoggedIn: true, LoginExpiresAt: []byte(`"2001-01-01T00:00:00Z"`)}},
	} {
		t.Run(name, func(t *testing.T) {
			s.panes = map[string]string{"%1": "spore/p/w1"}
			stubNudge(t, s)
			record(t, "%1", "spore/p/w1")
			if _, err := Nudge(false); !errors.Is(err, ErrLoggedOut) {
				t.Fatalf("err = %v, want ErrLoggedOut", err)
			}
			if len(s.sent) != 0 {
				t.Errorf("sent while logged out: %v", s.sent)
			}
			if left, _ := hooks.FailedPanes(); len(left) != 1 {
				t.Error("record dropped")
			}
		})
	}
}

// Without a readable auth status (no claude CLI, API-key host) the
// nudge goes ahead.
func TestNudge_UnknownAuthStatusProceeds(t *testing.T) {
	s := &nudgeStub{panes: map[string]string{"%1": "spore/p/w1"}, noAuth: true}
	stubNudge(t, s)
	record(t, "%1", "spore/p/w1")
	res, err := Nudge(false)
	if err != nil || len(res.Nudged) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestAuthStatusExpiry(t *testing.T) {
	now := time.Now()
	future := strconv.FormatInt(now.Add(time.Hour).UnixMilli(), 10)
	for raw, want := range map[string]bool{"": false, "null": false, future: false, "1000": true} {
		if got := (authStatus{LoggedIn: true, LoginExpiresAt: []byte(raw)}).expired(now); got != want {
			t.Errorf("expired(%q) = %v, want %v", raw, got, want)
		}
	}
}

// Under the Claude Code sandbox the credentials file is masked, and
// `claude auth status` reports logged out on a logged-in host: the
// state is unknown, so the nudge goes ahead with a warning.
func TestNudge_UnreadableCredentialsProceed(t *testing.T) {
	s := &nudgeStub{panes: map[string]string{"%1": "spore/p/w1"}, loggedOut: true, creds: credsUnreadable}
	stubNudge(t, s)
	record(t, "%1", "spore/p/w1")
	res, err := Nudge(false)
	if err != nil || len(res.Nudged) != 1 || len(s.sent) != 1 {
		t.Fatalf("res=%+v err=%v sent=%v", res, err, s.sent)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "unknown") {
		t.Errorf("warnings: %v", res.Warnings)
	}
}

func TestNudge_DryRunNeverRefuses(t *testing.T) {
	s := &nudgeStub{panes: map[string]string{"%1": "spore/p/w1"}, loggedOut: true}
	stubNudge(t, s)
	record(t, "%1", "spore/p/w1")
	res, err := Nudge(true)
	if err != nil {
		t.Fatalf("dry run refused: %v", err)
	}
	if len(res.Nudged) != 1 || len(s.sent) != 0 {
		t.Errorf("dry run: %+v sent=%v", res, s.sent)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "logged out") {
		t.Errorf("warnings: %v", res.Warnings)
	}
}

func TestNudge_DryRunUnreadableCredentialsWarnsOnce(t *testing.T) {
	s := &nudgeStub{panes: map[string]string{"%1": "spore/p/w1"}, loggedOut: true, creds: credsUnreadable}
	stubNudge(t, s)
	record(t, "%1", "spore/p/w1")
	res, err := Nudge(true)
	if err != nil {
		t.Fatalf("dry run refused: %v", err)
	}
	if len(res.Nudged) != 1 || len(s.sent) != 0 {
		t.Errorf("dry run: %+v sent=%v", res, s.sent)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "unknown") {
		t.Errorf("warnings: %v", res.Warnings)
	}
}

func TestCredentialsState(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	p := filepath.Join(dir, ".credentials.json")
	if got := credentialsState(); got != credsAbsent {
		t.Errorf("missing file: %v", got)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := credentialsState(); got != credsUnreadable {
		t.Errorf("empty file: %v", got)
	}
	if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := credentialsState(); got != credsReadable {
		t.Errorf("readable file: %v", got)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		if got := credentialsState(); got != credsUnreadable {
			t.Errorf("mode 000: %v", got)
		}
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.DevNull, p); err != nil {
		t.Fatal(err)
	}
	if got := credentialsState(); got != credsUnreadable {
		t.Errorf("/dev/null mask: %v", got)
	}
}
