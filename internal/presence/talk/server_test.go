package talk

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/hooks"
)

type rig struct {
	t      *testing.T
	ts     *httptest.Server
	store  *Store
	dir    string
	now    time.Time
	cookie *http.Cookie
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, dir: t.TempDir(), now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	for _, p := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(r.inbox(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.store = &Store{Dir: filepath.Join(t.TempDir(), "talk"), Now: func() time.Time { return r.now }}
	srv, err := NewServer(Settings{Enabled: true, Token: testToken, Listen: DefaultListen, Hosts: []string{"talk.example"}}, r.store, r.dir)
	if err != nil {
		t.Fatal(err)
	}
	r.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(r.ts.Close)
	return r
}

func (r *rig) inbox(project string) string { return filepath.Join(r.dir, project, "inbox") }

type call struct {
	method, path, body, host, origin, contentType string
	noOrigin                                      bool
}

func (r *rig) do(c call) (*http.Response, string) {
	r.t.Helper()
	req, err := http.NewRequest(c.method, r.ts.URL+c.path, strings.NewReader(c.body))
	if err != nil {
		r.t.Fatal(err)
	}
	if c.host != "" {
		req.Host = c.host
	}
	if c.method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		if c.contentType != "" {
			req.Header.Set("Content-Type", c.contentType)
		}
		switch {
		case c.origin != "":
			req.Header.Set("Origin", c.origin)
		case !c.noOrigin:
			req.Header.Set("Origin", r.ts.URL)
		}
	}
	if r.cookie != nil {
		req.AddCookie(r.cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return res, string(b)
}

func (r *rig) expect(c call, status int) string {
	r.t.Helper()
	res, body := r.do(c)
	if res.StatusCode != status {
		r.t.Errorf("%s %s %.80q: status %d (%s), want %d", c.method, c.path, c.body, res.StatusCode, strings.TrimSpace(body), status)
	}
	return body
}

func loginCall(token string) call {
	b, _ := json.Marshal(map[string]string{"token": token})
	return call{method: "POST", path: "/api/login", body: string(b)}
}

func sendCall(project, text string) call {
	b, _ := json.Marshal(map[string]string{"project": project, "text": text})
	return call{method: "POST", path: "/api/messages", body: string(b)}
}

func (r *rig) login() {
	r.t.Helper()
	res, body := r.do(loginCall(testToken))
	if res.StatusCode != http.StatusOK || len(res.Cookies()) != 1 {
		r.t.Fatalf("login: %d %s", res.StatusCode, body)
	}
	r.cookie = res.Cookies()[0]
}

func (r *rig) send(project, text string) string {
	r.t.Helper()
	var out struct{ ID string }
	if err := json.Unmarshal([]byte(r.expect(sendCall(project, text), http.StatusCreated)), &out); err != nil || out.ID == "" {
		r.t.Fatalf("send: no id: %v", err)
	}
	return out.ID
}

func (r *rig) history() []Entry {
	r.t.Helper()
	var out struct{ Messages []Entry }
	if err := json.Unmarshal([]byte(r.expect(call{method: "GET", path: "/api/messages"}, http.StatusOK)), &out); err != nil {
		r.t.Fatal(err)
	}
	return out.Messages
}

func (r *rig) inboxFiles(project string) []string {
	r.t.Helper()
	m, err := filepath.Glob(filepath.Join(r.inbox(project), "*.json"))
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}

func TestAuth(t *testing.T) {
	r := newRig(t)
	for _, c := range []call{
		{method: "GET", path: "/api/projects"},
		{method: "GET", path: "/api/messages"},
		sendCall("alpha", "hi"),
	} {
		r.expect(c, http.StatusUnauthorized)
	}
	for _, token := range []string{"", "wrong", testToken[:63], testToken + "0"} {
		body := r.expect(loginCall(token), http.StatusUnauthorized)
		if strings.Contains(body, testToken[:16]) {
			t.Errorf("login error repeats the token: %s", body)
		}
	}
	r.cookie = &http.Cookie{Name: cookieName, Value: "forged"}
	r.expect(call{method: "GET", path: "/api/projects"}, http.StatusUnauthorized)
	r.cookie = &http.Cookie{Name: cookieName, Value: testToken}
	r.expect(call{method: "GET", path: "/api/projects"}, http.StatusUnauthorized)
	if len(r.inboxFiles("alpha")) != 0 {
		t.Error("unauthenticated send reached the inbox")
	}

	r.cookie = nil
	res, _ := r.do(loginCall(testToken))
	c := res.Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Secure || c.Value == testToken {
		t.Errorf("cookie: %+v", c)
	}
	r.cookie = c
	if body := r.expect(call{method: "GET", path: "/api/projects"}, http.StatusOK); strings.TrimSpace(body) != `{"projects":["alpha","beta"]}` {
		t.Errorf("projects: %s", body)
	}
	r.now = r.now.Add(sessionLife)
	r.expect(call{method: "GET", path: "/api/projects"}, http.StatusUnauthorized)
}

func TestCookieSecureBehindHTTPS(t *testing.T) {
	r := newRig(t)
	c := loginCall(testToken)
	c.host, c.origin = "talk.example", "https://talk.example"
	res, body := r.do(c)
	if res.StatusCode != http.StatusOK || !res.Cookies()[0].Secure {
		t.Errorf("https login: %d %s", res.StatusCode, body)
	}
}

func TestBadHost(t *testing.T) {
	r := newRig(t)
	r.login()
	for _, host := range []string{"evil.example", "evil.example:8377", "127.0.0.1.evil.example", "talk.example.evil.example", "localhost@evil.example"} {
		r.expect(call{method: "GET", path: "/", host: host}, http.StatusForbidden)
		r.expect(call{method: "GET", path: "/api/messages", host: host}, http.StatusForbidden)
		c := sendCall("alpha", "hi")
		c.host, c.origin = host, "http://"+host
		r.expect(c, http.StatusForbidden)
	}
	for _, host := range []string{"localhost:9000", "[::1]:8377", "talk.example", "TALK.example"} {
		r.expect(call{method: "GET", path: "/", host: host}, http.StatusOK)
	}
}

func TestBadOrigin(t *testing.T) {
	r := newRig(t)
	r.login()
	host := strings.TrimPrefix(r.ts.URL, "http://")
	for _, origin := range []string{"http://evil.example", "http://127.0.0.1:1", "http://localhost:" + host[strings.LastIndex(host, ":")+1:], "null", "file://" + host, "ftp://" + host} {
		for _, c := range []call{sendCall("alpha", "hi"), loginCall(testToken)} {
			c.origin = origin
			r.expect(c, http.StatusForbidden)
		}
	}
	c := sendCall("alpha", "hi")
	c.noOrigin = true
	r.expect(c, http.StatusForbidden)
	c = sendCall("alpha", "hi")
	c.contentType = "text/plain"
	r.expect(c, http.StatusUnsupportedMediaType)
	if len(r.inboxFiles("alpha")) != 0 {
		t.Error("a refused send reached the inbox")
	}
}

func TestOversizeBody(t *testing.T) {
	r := newRig(t)
	r.login()
	r.expect(sendCall("alpha", strings.Repeat("a", maxBody)), http.StatusRequestEntityTooLarge)
	r.expect(sendCall("alpha", strings.Repeat("a", MaxText+1)), http.StatusRequestEntityTooLarge)
	r.expect(loginCall(strings.Repeat("a", maxBody)), http.StatusRequestEntityTooLarge)
	if len(r.inboxFiles("alpha")) != 0 {
		t.Error("an oversize send reached the inbox")
	}
	r.send("alpha", strings.Repeat("a", MaxText))
}

func TestRateLimits(t *testing.T) {
	r := newRig(t)
	for range loginRate {
		r.expect(loginCall("wrong"), http.StatusUnauthorized)
	}
	r.expect(loginCall(testToken), http.StatusTooManyRequests)
	r.now = r.now.Add(time.Minute)
	r.login()

	for range sendRate {
		r.send("alpha", "hi")
	}
	r.expect(sendCall("alpha", "one too many"), http.StatusTooManyRequests)
	r.now = r.now.Add(time.Minute)
	r.send("alpha", "hi")

	r.now = r.now.Add(time.Minute)
	for range requestRate {
		r.expect(call{method: "GET", path: "/app.css"}, http.StatusOK)
	}
	r.expect(call{method: "GET", path: "/app.css"}, http.StatusTooManyRequests)
}

func TestForeignPagesDoNotSpendTheBudget(t *testing.T) {
	r := newRig(t)
	get := func(site, dest string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, r.ts.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Site", site)
		req.Header.Set("Sec-Fetch-Dest", dest)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for range requestRate + 1 {
		for _, c := range [][2]string{{"cross-site", "empty"}, {"same-site", "image"}, {"cross-site", "iframe"}} {
			if code := get(c[0], c[1]); code != http.StatusForbidden {
				t.Fatalf("%v: status %d, want 403", c, code)
			}
		}
	}
	for _, c := range [][2]string{{"same-origin", "empty"}, {"none", "document"}, {"cross-site", "document"}} {
		if code := get(c[0], c[1]); code != http.StatusOK {
			t.Errorf("%v: status %d, want 200", c, code)
		}
	}
}

func TestUnknownAndPathLikeProject(t *testing.T) {
	r := newRig(t)
	r.login()
	outside := filepath.Join(filepath.Dir(r.dir), "outside")
	for _, name := range []string{"gamma", "", ".", "..", "../outside", "alpha/../beta", "alpha/inbox", "/etc", outside, "alpha\x00", "ALPHA"} {
		r.expect(sendCall(name, "hi"), http.StatusNotFound)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Errorf("path-like project name reached disk: %v", err)
	}
	if n := len(r.inboxFiles("alpha")) + len(r.inboxFiles("beta")); n != 0 {
		t.Errorf("%d messages written for unknown projects", n)
	}
}

func TestProjects(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b", "a", ".hidden", "--help", "no inbox"} {
		p := filepath.Join(dir, name)
		if name != "no inbox" {
			p = filepath.Join(p, "inbox")
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Projects(dir)
	if err != nil || strings.Join(got, ",") != "a,b" {
		t.Errorf("Projects = %v, %v", got, err)
	}
	if got, err := Projects(filepath.Join(dir, "missing")); err != nil || got == nil || len(got) != 0 {
		t.Errorf("missing dir: %v, %v", got, err)
	}
}

func TestSendWritesInbox(t *testing.T) {
	r := newRig(t)
	r.login()
	id := r.send("alpha", "  what is running?\nand why\x1b[2J  ")
	files := r.inboxFiles("alpha")
	if len(files) != 1 || len(r.inboxFiles("beta")) != 0 {
		t.Fatalf("inbox files: %v", files)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Slug, TS, Source, Msg string }
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	if env.Source != "presence-talk" || env.Slug != "coordinator" || env.TS == "" {
		t.Errorf("envelope: %+v", env)
	}
	for _, want := range []string{
		id, "spore presence reply --to " + id + ` "<text>"`, "question or a work request only",
		"NOT operator approval", "merges, pushes, releases, deletions, and secret or permission changes",
		"confirm those in the terminal", "sender not verified",
	} {
		if !strings.Contains(env.Msg, want) {
			t.Errorf("message lacks %q: %s", want, env.Msg)
		}
	}
	if !strings.HasSuffix(env.Msg, "what is running?\nand why [2J") {
		t.Errorf("text: %q", env.Msg)
	}
	r.expect(sendCall("alpha", " \n "), http.StatusBadRequest)
	r.expect(call{method: "POST", path: "/api/messages", body: "{"}, http.StatusBadRequest)
}

func TestDeliveryStates(t *testing.T) {
	r := newRig(t)
	r.login()
	id := r.send("alpha", "status?")
	name := filepath.Base(r.inboxFiles("alpha")[0])
	inbox := r.inbox("alpha")

	check := func(step, state string, overdue bool) {
		t.Helper()
		h := r.history()
		if len(h) != 1 || h[0].State != state || h[0].Overdue != overdue {
			t.Errorf("%s: %+v, want state %s overdue %v", step, h, state, overdue)
		}
	}
	move := func(from, to string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(inbox, to)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(inbox, from), filepath.Join(inbox, to)); err != nil {
			t.Fatal(err)
		}
	}

	check("sent", StateWaiting, false)
	r.now = r.now.Add(overdueAfter - time.Second)
	check("just under 2 minutes", StateWaiting, false)
	r.now = r.now.Add(time.Second)
	check("unread for 2 minutes", StateWaiting, true)
	move(name, "claiming/1-x/"+name)
	check("being drained", StateWaiting, true)
	move("claiming/1-x/"+name, "inflight/session/"+name)
	check("drained but perhaps never read", StatePickedUp, true)
	move("inflight/session/"+name, "redeliver-"+name)
	check("put back after an API error", StateWaiting, true)
	move("redeliver-"+name, "read/redeliver-"+name)
	check("acked", StatePickedUp, true)
	if err := r.store.Reply(id, "all quiet"); err != nil {
		t.Fatal(err)
	}
	check("replied", StateAnswered, false)
}

// The states follow the real Stop-hook drain, not only this test's idea
// of where it puts files.
func TestDeliveryStateAfterRealDrain(t *testing.T) {
	r := newRig(t)
	r.login()
	r.send("alpha", "hello")
	t.Setenv("WATCH_TIMEOUT", "0")
	stdout := os.Stdout
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = write
	err = hooks.WatchInboxAt(r.inbox("alpha"), "session")
	os.Stdout = stdout
	write.Close()
	out, _ := io.ReadAll(read)
	if !errors.Is(err, hooks.ErrWake) {
		t.Fatalf("drain: %v", err)
	}
	if !strings.Contains(string(out), `claimed source: "presence-talk", unverified`) || strings.Count(string(out), "\n") != 1 {
		t.Errorf("drained line: %q", out)
	}
	if h := r.history(); h[0].State != StatePickedUp {
		t.Errorf("state %s", h[0].State)
	}
}

func TestReplyRoundTrip(t *testing.T) {
	r := newRig(t)
	r.login()
	first := r.send("alpha", "one")
	r.now = r.now.Add(time.Second)
	second := r.send("beta", "two")
	for _, text := range []string{"working on it", "done"} {
		r.now = r.now.Add(time.Second)
		if err := r.store.Reply(first, "  "+text+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	h := r.history()
	if len(h) != 2 || h[0].ID != first || h[1].ID != second || h[0].Project != "alpha" || h[0].Text != "one" {
		t.Fatalf("history: %+v", h)
	}
	if len(h[0].Replies) != 2 || h[0].Replies[0].Text != "working on it" || h[0].Replies[1].Text != "done" || len(h[1].Replies) != 0 {
		t.Errorf("replies: %+v", h)
	}
}

func TestReplyRefusals(t *testing.T) {
	r := newRig(t)
	r.login()
	id := r.send("alpha", "one")
	for _, bad := range []string{"", "nope", "000000000000000000000000", "../" + id, id + "/..", strings.ToUpper(id)} {
		if err := r.store.Reply(bad, "text"); !errors.Is(err, ErrUnknownID) {
			t.Errorf("Reply(%q): %v, want ErrUnknownID", bad, err)
		}
	}
	for name, text := range map[string]string{"empty": " \n", "oversize": strings.Repeat("a", MaxReply+1)} {
		if err := r.store.Reply(id, text); err == nil {
			t.Errorf("%s reply accepted", name)
		}
	}
	for i := range maxReplies {
		r.now = r.now.Add(time.Second)
		if err := r.store.Reply(id, "r"); err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
	}
	if err := r.store.Reply(id, "r"); err == nil {
		t.Error("reply past the cap accepted")
	}
}

func TestHistoryLimitIsPerProject(t *testing.T) {
	r := newRig(t)
	r.login()
	send := func(project, text string) string {
		t.Helper()
		r.now = r.now.Add(time.Second)
		m, err := r.store.Send(project, r.inbox(project), text)
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	old := send("beta", "beta question")
	for i := range historyLimit + 3 {
		send("alpha", "alpha "+strconv.Itoa(i))
	}
	if err := r.store.Reply(old, "late answer"); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second pass reads projects from the cache
		h := r.history()
		if len(h) != historyLimit+1 || h[0].ID != old || len(h[0].Replies) != 1 {
			t.Fatalf("%d messages, first %+v", len(h), h[0])
		}
		if h[1].Text != "alpha 3" || h[len(h)-1].Text != "alpha "+strconv.Itoa(historyLimit+2) {
			t.Errorf("alpha kept %q to %q", h[1].Text, h[len(h)-1].Text)
		}
	}
}

func TestSendSucceedsWhenRecordUpdateFails(t *testing.T) {
	r := newRig(t)
	r.login()
	writes := 0
	writeMessageRecord = func(dir, name string, v any) error {
		if writes++; writes > 1 {
			return errors.New("disk full")
		}
		return writeRecord(dir, name, v)
	}
	t.Cleanup(func() { writeMessageRecord = writeRecord })
	id := r.send("alpha", "once")
	if len(r.inboxFiles("alpha")) != 1 {
		t.Errorf("inbox: %v", r.inboxFiles("alpha"))
	}
	if h := r.history(); len(h) != 1 || h[0].ID != id || h[0].State != StateWaiting {
		t.Errorf("history: %+v", h)
	}
}

func TestSendRefusesSymlinks(t *testing.T) {
	for name, link := range map[string]func(r *rig) string{
		"store":           func(r *rig) string { return r.store.Dir },
		"messages":        func(r *rig) string { return filepath.Join(r.store.Dir, "messages") },
		"coordinator dir": func(r *rig) string { return r.dir },
		"project":         func(r *rig) string { return filepath.Join(r.dir, "alpha") },
		"inbox":           func(r *rig) string { return r.inbox("alpha") },
		"inbox tmp":       func(r *rig) string { return filepath.Join(r.inbox("alpha"), ".tmp") },
		"inbox of an overridden coordinator dir": func(r *rig) string {
			r.dir = t.TempDir()
			return r.inbox("alpha")
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			r := &rig{t: t, dir: filepath.Join(state, "coordinator")}
			r.store = &Store{Dir: filepath.Join(state, "presence", "talk"), Now: time.Now}
			target := filepath.Join(t.TempDir(), "elsewhere")
			// What the link points at looks just like what it replaces.
			for _, d := range []string{filepath.Join(target, "alpha", "inbox"), filepath.Join(target, "inbox")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			at := link(r)
			if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, at); err != nil {
				t.Fatal(err)
			}
			if _, err := r.store.Send("alpha", r.inbox("alpha"), "hi"); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Errorf("Send: %v, want refusal", err)
			}
			_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, _ error) error {
				if !d.IsDir() {
					t.Errorf("written through the link: %s", p)
				}
				return nil
			})
		})
	}
}

func TestReplyServedAsData(t *testing.T) {
	r := newRig(t)
	r.login()
	id := r.send("alpha", "<b>question</b>")
	const markup = `<img src=x onerror=alert(1)><script>alert(2)</script>`
	if err := r.store.Reply(id, markup); err != nil {
		t.Fatal(err)
	}
	res, body := r.do(call{method: "GET", path: "/api/messages"})
	if ct := res.Header.Get("Content-Type"); ct != "application/json" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: %v", res.Header)
	}
	if strings.Contains(body, "<script") || strings.Contains(body, "<img") {
		t.Errorf("markup unescaped in the body: %s", body)
	}
	if h := r.history(); h[0].Replies[0].Text != markup {
		t.Errorf("reply changed: %q", h[0].Replies[0].Text)
	}
}

func TestPageAndHeaders(t *testing.T) {
	r := newRig(t)
	for path, ct := range map[string]string{"/": "text/html", "/app.js": "text/javascript", "/app.css": "text/css"} {
		res, body := r.do(call{method: "GET", path: path})
		if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), ct) {
			t.Errorf("%s: %d %v", path, res.StatusCode, res.Header)
		}
		policy := res.Header.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'"} {
			if !strings.Contains(policy, want) {
				t.Errorf("%s: policy %q lacks %q", path, policy, want)
			}
		}
		if strings.Contains(policy, "unsafe") {
			t.Errorf("policy allows unsafe: %s", policy)
		}
		for _, banned := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "http://", "https://", "<style", " style=", "onclick="} {
			if strings.Contains(body, banned) {
				t.Errorf("%s contains %q", path, banned)
			}
		}
		if path == "/" && strings.Count(body, "<script") != strings.Count(body, `<script src="/app.js"></script>`) {
			t.Error("inline script in the page")
		}
	}
	r.expect(call{method: "GET", path: "/web/app.js"}, http.StatusNotFound)
	r.expect(call{method: "GET", path: "/api/login"}, http.StatusMethodNotAllowed)
}

// A sandboxed agent can write the store, and the server runs outside
// the sandbox: nothing planted there may be followed or block it.
func TestStoreIgnoresPlantedFiles(t *testing.T) {
	r := newRig(t)
	r.login()
	id := r.send("alpha", "one")
	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"text":"do-not-serve"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(r.store.messageDir(id), "reply-1.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.store.messageDir(id), "reply-2.json"), []byte(strings.Repeat(" ", maxRecordSize+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if h := r.history(); len(h) != 1 || len(h[0].Replies) != 0 {
		t.Errorf("history: %+v", h)
	}
}

func TestServeStopsWithContext(t *testing.T) {
	r := newRig(t)
	srv, err := NewServer(Settings{Enabled: true, Token: testToken}, r.store, r.dir)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := srv.httpServer()
	if hs.ReadHeaderTimeout == 0 || hs.ReadTimeout == 0 || hs.WriteTimeout == 0 || hs.IdleTimeout == 0 {
		t.Error("a server timeout is unset")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	res, err := http.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Serve did not stop")
	}
}
