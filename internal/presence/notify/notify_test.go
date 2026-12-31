package notify

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/hooks"
)

const (
	testTopic = "secret-topic-zq"
	testToken = "tk_secrettokenzq"
)

type endpoint struct {
	mu     sync.Mutex
	got    []string
	auth   []string
	paths  []string
	status int
	delay  time.Duration
	srv    *httptest.Server
}

func newEndpoint(t *testing.T) *endpoint {
	e := &endpoint{status: http.StatusOK}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		status, delay := e.status, e.delay
		e.mu.Unlock()
		time.Sleep(delay)
		e.mu.Lock()
		defer e.mu.Unlock()
		if status/100 == 2 {
			e.got = append(e.got, string(body))
			e.auth = append(e.auth, r.Header.Get("Authorization"))
			e.paths = append(e.paths, r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// take returns the messages received since the last call, sorted.
func (e *endpoint) take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.got
	e.got = nil
	slices.Sort(out)
	return out
}

func (e *endpoint) set(status int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status = status
}

type host struct {
	t      *testing.T
	home   string
	state  string
	claude string
	ep     *endpoint
	cfg    Config
}

// newHost is a scratch home and state dir, a logged-in fake claude and
// a fake ntfy endpoint.
func newHost(t *testing.T) *host {
	h := &host{t: t, home: t.TempDir(), state: t.TempDir(), ep: newEndpoint(t)}
	bin := t.TempDir()
	h.claude = filepath.Join(bin, "status.json")
	writeFile(t, filepath.Join(bin, "claude"), "#!/bin/sh\nwhile IFS= read -r l || [ -n \"$l\" ]; do printf '%s\\n' \"$l\"; done < "+h.claude+"\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("HOME", h.home)
	t.Setenv("XDG_STATE_HOME", h.state)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(h.home, ".claude"))
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", "")
	h.login(`{"loggedIn": true}`)
	h.cfg = Config{URL: h.ep.srv.URL, Topic: testTopic}
	return h
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *host) login(json string) { writeFile(h.t, h.claude, json+"\n") }

func (h *host) expiresIn(d time.Duration) {
	h.login(fmt.Sprintf(`{"loggedIn": true, "loginExpiresAt": %d}`, time.Now().Add(d).UnixMilli()))
}

func (h *host) run() error {
	h.t.Helper()
	return Run(h.cfg, Options{Out: io.Discard})
}

// pass runs one pass and checks exactly want was received.
func (h *host) pass(want ...string) {
	h.t.Helper()
	if err := h.run(); err != nil {
		h.t.Fatalf("run: %v", err)
	}
	h.expect(want...)
}

func (h *host) expect(want ...string) {
	h.t.Helper()
	got := h.ep.take()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		h.t.Fatalf("sent %q, want %q", got, want)
	}
}

func (h *host) ledger(project string) string {
	return filepath.Join(h.state, "spore", project, events.FileName)
}

func (h *host) record(project string, e events.Event) {
	h.t.Helper()
	if err := events.Append(project, e); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) done(project, slug string) {
	h.t.Helper()
	h.record(project, events.Event{Kind: events.TaskDone, Slug: slug})
}

func (h *host) claim(name string) string {
	path := filepath.Join(h.state, "spore", "alerts", name)
	writeFile(h.t, path, "2026-01-02T03:04:05Z body with /a/path and a@b.example\n")
	return path
}

// reraise replaces a claim the way a release and a new alert would.
func (h *host) reraise(path string) {
	h.t.Helper()
	at := time.Now().Add(time.Second)
	if err := os.Chtimes(path, at, at); err != nil {
		h.t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func TestUnconfigured(t *testing.T) {
	h := newHost(t)
	if _, err := LoadConfig(); err != ErrNotConfigured {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
	if _, err := os.Stat(filepath.Join(h.state, "spore")); !os.IsNotExist(err) {
		t.Fatalf("loading the config touched the state dir: %v", err)
	}
}

func TestMaskedSettings(t *testing.T) {
	h := newHost(t)
	old := mountInfoPath
	t.Cleanup(func() { mountInfoPath = old })
	mountInfoPath = filepath.Join(t.TempDir(), "mountinfo")
	real, err := filepath.EvalSymlinks(h.home)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, mountInfoPath, "36 25 0:32 / "+real+"/.config/spore ro,nosuid shared:1 - tmpfs tmpfs rw\n")
	if _, err := LoadConfig(); err != ErrMasked {
		t.Fatalf("masked dir: err = %v, want ErrMasked", err)
	}

	writeFile(t, mountInfoPath, "")
	path := filepath.Join(h.home, ".config", "spore", "presence", "notify.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.DevNull, path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(); err != ErrMasked {
		t.Fatalf("/dev/null file: err = %v, want ErrMasked", err)
	}
}

func (h *host) settings(mode os.FileMode, body string) {
	h.t.Helper()
	path := filepath.Join(h.home, ".config", "spore", "presence", "notify.toml")
	writeFile(h.t, path, body)
	if err := os.Chmod(path, mode); err != nil {
		h.t.Fatal(err)
	}
}

func TestConfig(t *testing.T) {
	h := newHost(t)
	h.settings(0o600, "url = \"https://ntfy.example\" # base\ntopic = \"t-1\"\ntoken = \"tk_x\"\nkinds = [\"finished\"]\n")
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.URL != "https://ntfy.example" || c.Topic != "t-1" || c.Token != "tk_x" || !c.Enabled(KindFinished) || c.Enabled(KindLogin) {
		t.Fatalf("config = %+v", c)
	}

	for _, url := range []string{"http://127.0.0.1:1", "http://localhost/ntfy", "http://[::1]:2"} {
		h.settings(0o600, "url = \""+url+"\"\ntopic = \"t\"\n")
		if _, err := LoadConfig(); err != nil {
			t.Fatalf("%s: %v", url, err)
		}
	}

	h.settings(0o640, "url = \"https://ntfy.example\"\ntopic = \"t\"\n")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "0640") {
		t.Fatalf("loose mode: err = %v", err)
	}

	secretURL := "https://secret-host.example/" + testTopic
	bad := []string{
		"",
		"url = \"http://secret-host.example\"\ntopic = \"t\"",
		"url = \"https://user:" + testToken + "@secret-host.example\"\ntopic = \"t\"",
		"url = \"" + secretURL + "?k=" + testToken + "\"\ntopic = \"t\"",
		"url = \"" + secretURL + "\"\ntopic = \"" + testTopic + "/x\"",
		"url = \"" + secretURL + "\"\ntopic = \"t\"\ntoken = \"" + testToken + " x\"",
		"url = \"" + secretURL + "\"\ntopic = \"t\"\nkinds = \"" + testToken + "\"",
		"url = \"" + secretURL + "\"\ntopic = \"t\"\nkinds = [\"" + testToken + "\"]",
		testToken + " = 1",
		secretURL,
		"[" + testTopic + "]\nurl = \"x\"",
		"url = \"%zz secret-host.example\"\ntopic = \"t\"",
	}
	for _, body := range bad {
		h.settings(0o600, body+"\n")
		_, err := LoadConfig()
		if err == nil || err == ErrNotConfigured {
			t.Fatalf("%q: err = %v, want a config error", body, err)
		}
		noSecrets(t, err.Error())
	}
}

func noSecrets(t *testing.T, s string) {
	t.Helper()
	for _, secret := range []string{testTopic, testToken, "secret-host", "127.0.0.1", "http://"} {
		if strings.Contains(s, secret) {
			t.Fatalf("%q leaks %q", s, secret)
		}
	}
}

func TestSendErrorsNameNoSecret(t *testing.T) {
	ep := newEndpoint(t)
	old := sendTimeout
	t.Cleanup(func() { sendTimeout = old })
	sendTimeout = 200 * time.Millisecond

	redirected := newEndpoint(t)
	redirect := httptest.NewServer(http.RedirectHandler(redirected.srv.URL, http.StatusTemporaryRedirect))
	t.Cleanup(redirect.Close)
	tlsSrv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsSrv.Close)
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	ep.delay = time.Second

	for name, url := range map[string]string{
		"status 307":  redirect.URL,
		"certificate": tlsSrv.URL,
		"refused":     dead.URL,
		"timed out":   ep.srv.URL,
	} {
		err := send(Config{URL: url, Topic: testTopic, Token: testToken}, "x")
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: err = %v", name, err)
		}
		noSecrets(t, err.Error())
	}
	dns := &url.Error{Op: "Post", URL: "https://secret-host.example/" + testTopic,
		Err: &net.OpError{Op: "dial", Err: &net.DNSError{Name: "secret-host.example", Err: "no such host"}}}
	if got := reason(dns); got != "cannot resolve the host" {
		t.Fatalf("dns: reason = %q", got)
	}
	redirected.take()
	if len(redirected.paths) != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestSendTest(t *testing.T) {
	h := newHost(t)
	h.cfg.Token = testToken
	h.cfg.URL += "/"
	if err := SendTest(h.cfg); err != nil {
		t.Fatal(err)
	}
	h.expect("spore: test message")
	if h.ep.auth[0] != "Bearer "+testToken || h.ep.paths[0] != "/"+testTopic {
		t.Fatalf("auth %q path %q", h.ep.auth[0], h.ep.paths[0])
	}
}

func TestFirstRunSendsNoHistory(t *testing.T) {
	h := newHost(t)
	root := t.TempDir()
	events.NoteRoot("grocery", root)
	h.done("grocery", "old-task")
	writeFile(t, filepath.Join(root, ".spore", "stuck", "state", "escalated-A-3"), "")
	h.claim("usage-limit")
	h.claim("coordinator-crash@grocery")

	h.pass("spore: usage limit reached", "grocery: needs you, coordinator keeps crashing")
	h.pass()
	h.done("grocery", "add-list-export")
	h.pass("grocery: finished, add-list-export")
	h.pass()
}

func TestFinishedOnce(t *testing.T) {
	h := newHost(t)
	h.pass()
	phase := func(to string) {
		h.record("grocery", events.Event{Kind: events.RolePhase, Slug: "export", Detail: to})
	}
	phase("done")
	h.pass("grocery: finished, export")
	h.done("grocery", "export")
	h.pass()

	// A reopen is a new cycle.
	phase("engineer-initial")
	phase("done")
	h.done("grocery", "export")
	h.pass("grocery: finished, export")
}

// A forced done over unmerged commits is not "finished": the brief
// says it was closed that way, and so does the alert.
func TestForcedDone(t *testing.T) {
	h := newHost(t)
	h.pass()
	forced := func(slug string) {
		h.record("grocery", events.Event{Kind: events.TaskDone, Slug: slug, Fields: map[string]string{"unmerged_discarded": "abc1234 wip"}})
	}
	forced("export")
	h.record("grocery", events.Event{Kind: events.InboxWake, Slug: "coordinator", Detail: "typed a wake line"})
	h.pass("grocery: closed with unmerged commits, export")

	// A finish still queued takes the later wording.
	h.ep.set(http.StatusInternalServerError)
	h.record("grocery", events.Event{Kind: events.RolePhase, Slug: "import", Detail: "done"})
	if err := h.run(); err == nil {
		t.Fatal("run: want a send error")
	}
	forced("import")
	h.ep.set(http.StatusOK)
	h.pass("grocery: closed with unmerged commits, import")
}

func TestNeedsYou(t *testing.T) {
	h := newHost(t)
	root := t.TempDir()
	events.NoteRoot("grocery", root)
	h.done("grocery", "seed")
	h.pass()

	marker := filepath.Join(root, ".spore", "export", "state", "escalated-A-3")
	writeFile(t, marker, "")
	h.record("grocery", events.Event{Kind: events.RolePhase, Slug: "export", Detail: "escalated",
		Fields: map[string]string{"reviewer": "A", "reviewer_round": "3"}})
	h.pass("grocery: needs you, export escalated")
	h.pass()

	// The marker alone reports an escalation whose event was lost.
	writeFile(t, filepath.Join(root, ".spore", "import", "state", "escalated-B-3"), "")
	h.pass("grocery: needs you, import escalated")

	// Cleared and raised again is a new incident.
	remove(t, marker)
	h.pass()
	writeFile(t, marker, "")
	h.pass("grocery: needs you, export escalated")

	h.record("grocery", events.Event{Kind: events.WorkerCrashLoop, Slug: "a-worker", Detail: "text /a/path"})
	h.record("grocery", events.Event{Kind: events.RoleCrashLoop, Slug: "a-role", Fields: map[string]string{"role": "engineer"}})
	h.record("grocery", events.Event{Kind: events.CoordinatorCrash, Detail: "text"})
	h.pass("grocery: needs you, a-worker keeps crashing", "grocery: needs you, a-role keeps crashing",
		"grocery: needs you, coordinator keeps crashing")
	h.pass()
}

func TestUnreadableRootDoesNotResendEscalations(t *testing.T) {
	h := newHost(t)
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	events.NoteRoot("grocery", root)
	h.done("grocery", "seed")
	h.pass()
	writeFile(t, filepath.Join(root, ".spore", "export", "state", "escalated-A-3"), "")
	h.pass("grocery: needs you, export escalated")

	rootFile := filepath.Join(h.state, "spore", "grocery", events.RootFile)
	remove(t, rootFile)
	if err := os.Mkdir(rootFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.run(); err == nil || !strings.Contains(err.Error(), "grocery: project root unreadable") {
		t.Fatalf("err = %v", err)
	}
	h.expect()
	remove(t, rootFile)
	events.NoteRoot("grocery", root)
	h.pass()

	// The repo root is away for a pass.
	if err := os.Rename(root, root+".away"); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if err := os.Rename(root+".away", root); err != nil {
		t.Fatal(err)
	}
	h.pass()
}

func TestOldEventsStillEndIncidents(t *testing.T) {
	h := newHost(t)
	h.pass()
	h.done("grocery", "export")
	h.pass("grocery: finished, export")

	// The sender was off for longer than it keeps news: the restart is
	// stale, the finish after it is not.
	h.record("grocery", events.Event{Kind: events.TaskStart, Slug: "export", TS: time.Now().Add(-outboxMaxAge - time.Hour)})
	h.record("grocery", events.Event{Kind: events.TaskDone, Slug: "old", TS: time.Now().Add(-outboxMaxAge - time.Hour)})
	h.done("grocery", "export")
	h.pass("grocery: finished, export")
}

func TestCoordinatorCrashClaimAndEventOnce(t *testing.T) {
	h := newHost(t)
	h.pass()
	claim := h.claim("coordinator-crash@grocery")
	h.record("grocery", events.Event{Kind: events.CoordinatorCrash})
	h.pass("grocery: needs you, coordinator keeps crashing")
	h.pass()
	remove(t, claim)
	h.pass()
	h.claim("coordinator-crash@grocery")
	h.pass("grocery: needs you, coordinator keeps crashing")
}

func TestLoggedOut(t *testing.T) {
	h := newHost(t)
	h.pass()
	out := []string{textLoggedOut}

	h.login(`{"loggedIn": false}`)
	h.pass(out...)
	h.pass()
	// The claim of the same outage adds nothing.
	claim := h.claim("login")
	h.pass()

	// Released and raised again between passes.
	h.reraise(claim)
	h.pass(out...)

	remove(t, claim)
	h.login(`{"loggedIn": true}`)
	h.pass()
	h.claim("login")
	h.pass(out...)
	h.pass()
}

func TestMaskedCredentialsIsNotALogout(t *testing.T) {
	h := newHost(t)
	h.login(`{"loggedIn": false}`)
	creds := filepath.Join(h.home, ".claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(creds), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.DevNull, creds); err != nil {
		t.Fatal(err)
	}
	if err := h.run(); err == nil || !strings.Contains(err.Error(), "login state unknown") {
		t.Fatalf("err = %v", err)
	}
	h.expect()
}

func TestLoginExpiry(t *testing.T) {
	h := newHost(t)
	day := 24 * time.Hour
	warns := func() {
		t.Helper()
		if err := h.run(); err != nil {
			t.Fatal(err)
		}
		got := h.ep.take()
		if len(got) != 1 || !strings.HasPrefix(got[0], "spore: Claude login ends ") {
			t.Fatalf("sent %q, want one expiry warning", got)
		}
	}
	h.expiresIn(10 * day)
	h.pass()
	h.expiresIn(6 * day)
	warns()
	h.pass()
	h.expiresIn(6*day + time.Hour)
	h.pass()
	h.expiresIn(day)
	warns()
	h.pass()
	h.expiresIn(30 * day)
	h.pass()
	h.expiresIn(day)
	warns()
}

func TestUsageLimitResetAndClaimAgain(t *testing.T) {
	h := newHost(t)
	h.pass()
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Minute)
	if err := hooks.SaveLimitResume("grocery", hooks.LimitResume{ResetAt: reset, FireAt: reset}); err != nil {
		t.Fatal(err)
	}
	h.claim("usage-limit@grocery")
	claim := h.claim("usage-limit")
	want := "spore: usage limit reached, resets " + hooks.FormatResumeTime(reset)
	h.pass(want)
	h.pass()
	remove(t, claim)
	h.pass()
	h.claim("usage-limit")
	h.pass(want)
}

func TestEndedIncidentDoesNotDedupeTheNext(t *testing.T) {
	h := newHost(t)
	root := t.TempDir()
	events.NoteRoot("grocery", root)
	h.done("grocery", "seed")
	h.pass()

	h.ep.set(http.StatusServiceUnavailable)
	h.done("grocery", "export")
	h.record("grocery", events.Event{Kind: events.RolePhase, Slug: "import", Detail: "escalated",
		Fields: map[string]string{"reviewer": "A", "reviewer_round": "3"}})
	if err := h.run(); err == nil {
		t.Fatal("want a send error")
	}
	h.record("grocery", events.Event{Kind: events.TaskStart, Slug: "export"})
	h.record("grocery", events.Event{Kind: events.TaskStart, Slug: "import"})
	if err := h.run(); err == nil {
		t.Fatal("want a send error")
	}
	h.ep.set(http.StatusOK)
	h.pass("grocery: finished, export", "grocery: needs you, import escalated")

	h.done("grocery", "export")
	writeFile(t, filepath.Join(root, ".spore", "import", "state", "escalated-A-3"), "")
	h.pass("grocery: finished, export", "grocery: needs you, import escalated")
	h.pass()
}

func TestOldMarkerIsNotSent(t *testing.T) {
	h := newHost(t)
	root := t.TempDir()
	events.NoteRoot("grocery", root)
	h.done("grocery", "seed")
	h.pass()

	// Raised after the first run, while the sender was off.
	dir := filepath.Join(h.state, "spore", "presence")
	rec, _, err := loadRecord(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	rec.Started = time.Now().Add(-4 * outboxMaxAge)
	if err := rec.save(dir); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, ".spore", "export", "state", "escalated-A-3")
	writeFile(t, marker, "")
	old := time.Now().Add(-outboxMaxAge - time.Hour)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	h.pass()
}

func TestKinds(t *testing.T) {
	h := newHost(t)
	root := t.TempDir()
	events.NoteRoot("grocery", root)
	h.cfg.Kinds = map[string]bool{KindFinished: true}
	h.pass()
	writeFile(t, filepath.Join(root, ".spore", "a", "state", "escalated-A-3"), "")
	h.login(`{"loggedIn": false}`)
	h.claim("usage-limit")
	h.record("grocery", events.Event{Kind: events.WorkerCrashLoop, Slug: "a"})
	h.done("grocery", "a")
	h.pass("grocery: finished, a")
	h.cfg.Kinds = nil
	h.pass(textLoggedOut, "spore: usage limit reached")
}

func TestFailedSendThenRetry(t *testing.T) {
	h := newHost(t)
	h.pass()
	h.done("grocery", "a")
	h.claim("usage-limit")
	h.ep.set(http.StatusServiceUnavailable)
	err := h.run()
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v", err)
	}
	noSecrets(t, err.Error())
	h.expect()
	h.ep.set(http.StatusOK)
	h.pass("grocery: finished, a", "spore: usage limit reached")
	h.pass()
}

func TestSameSecondAndTruncatedLine(t *testing.T) {
	h := newHost(t)
	at := time.Now()
	add := func(slug string) {
		h.record("grocery", events.Event{Kind: events.TaskDone, Slug: slug, TS: at})
	}
	add("a")
	h.pass()
	add("b")
	h.pass("grocery: finished, b")
	add("c")
	h.pass("grocery: finished, c")

	line := fmt.Sprintf(`{"ts":%q,"kind":"task.done","slug":"d"}`, at.UTC().Format(time.RFC3339))
	appendRaw(t, h.ledger("grocery"), line[:20])
	h.pass()
	appendRaw(t, h.ledger("grocery"), line[20:]+"\n")
	h.pass("grocery: finished, d")
}

func appendRaw(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestRotation(t *testing.T) {
	h := newHost(t)
	old := events.MaxBytes
	t.Cleanup(func() { events.MaxBytes = old })
	events.MaxBytes = 300
	at := time.Now()
	var want []string
	n := 0
	add := func() {
		n++
		slug := fmt.Sprintf("t%02d", n)
		h.record("grocery", events.Event{Kind: events.TaskDone, Slug: slug, TS: at})
		want = append(want, "grocery: finished, "+slug)
	}
	check := func() {
		t.Helper()
		h.pass(want...)
		want = nil
	}
	add()
	h.pass()
	want = nil
	// One to three events per pass crosses rotations at every offset.
	for i := range 12 {
		for range i%3 + 1 {
			add()
		}
		check()
	}
	if _, err := os.Stat(h.ledger("grocery") + ".1"); err != nil {
		t.Fatalf("no rotation happened: %v", err)
	}
}

func TestCorruptProjectDoesNotStopOthers(t *testing.T) {
	h := newHost(t)
	h.done("bakery", "seed")
	h.done("grocery", "seed")
	h.pass()

	remove(t, h.ledger("bakery"))
	if err := os.Mkdir(h.ledger("bakery"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.done("grocery", "a")
	appendRaw(t, h.ledger("grocery"), "{not json "+testToken+"\n")
	h.done("grocery", "b")

	err := h.run()
	if err == nil || !strings.Contains(err.Error(), "bakery: events unreadable") || !strings.Contains(err.Error(), "grocery: skipped 1 corrupt") {
		t.Fatalf("err = %v", err)
	}
	noSecrets(t, err.Error())
	h.expect("grocery: finished, a", "grocery: finished, b")
}

func TestCorruptRecordStartsOver(t *testing.T) {
	h := newHost(t)
	h.done("grocery", "a")
	h.pass()
	writeFile(t, filepath.Join(h.state, "spore", "presence", recordFile), "{")
	if err := h.run(); !errors.Is(err, errCorrupt) {
		t.Fatalf("err = %v", err)
	}
	h.expect()
	h.pass()
}

func TestDryRunWritesNothing(t *testing.T) {
	h := newHost(t)
	h.pass()
	h.done("grocery", "a")
	h.claim("usage-limit")
	rec := filepath.Join(h.state, "spore", "presence", recordFile)
	sum := func() [32]byte {
		b, err := os.ReadFile(rec)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(b)
	}
	before := sum()
	var out bytes.Buffer
	if err := Run(h.cfg, Options{DryRun: true, Out: &out}); err != nil {
		t.Fatal(err)
	}
	want := "would send: spore: usage limit reached\nwould send: grocery: finished, a\n"
	if out.String() != want || sum() != before {
		t.Fatalf("out = %q, record changed = %v", out.String(), sum() != before)
	}
	h.expect()
}

func TestConcurrentPassesSendOnce(t *testing.T) {
	h := newHost(t)
	h.pass()
	h.done("grocery", "a")
	h.claim("usage-limit")
	h.ep.delay = 50 * time.Millisecond
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.run(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	h.expect("grocery: finished, a", "spore: usage limit reached")
}

func TestNamesAreScrubbed(t *testing.T) {
	for in, want := range map[string]string{
		"add-list-export":                 "add-list-export",
		"/home/someone/x":                 "unknown",
		"someone@example.com":             "unknown",
		"two words\nand a line":           "two-words-and-a-line",
		"ghp_abcdefghijklmnopqrstuvwxyz0": "redacted",
		strings.Repeat("a", 100):          strings.Repeat("a", maxName),
		"":                                "unknown",
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}
