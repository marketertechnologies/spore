package main

import (
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/versality/spore/internal/ghapp"
)

// fetchOrigin is a local stand-in for origin: a bare repo with main and
// development, made from src.
type fetchOrigin struct {
	t         *testing.T
	src, bare string
}

func newFetchOrigin(t *testing.T) *fetchOrigin {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "t")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "t@example.invalid")
	}
	dir := t.TempDir()
	o := &fetchOrigin{t: t, src: filepath.Join(dir, "src"), bare: filepath.Join(dir, "acme", "proj.git")}
	gitOut(t, dir, "init", "-q", "-b", "main", o.src)
	gitOut(t, o.src, "commit", "-q", "--allow-empty", "-m", "one")
	gitOut(t, o.src, "branch", "development")
	gitOut(t, dir, "clone", "-q", "--bare", o.src, o.bare)
	return o
}

// advance commits a file on branch and publishes it, returning the new tip.
func (o *fetchOrigin) advance(branch string) string {
	o.t.Helper()
	gitOut(o.t, o.src, "checkout", "-q", branch)
	f := filepath.Join(o.src, branch+".txt")
	b, _ := os.ReadFile(f)
	if err := os.WriteFile(f, append(b, "more\n"...), 0o644); err != nil {
		o.t.Fatal(err)
	}
	gitOut(o.t, o.src, "add", "-A")
	gitOut(o.t, o.src, "commit", "-q", "-m", "more")
	gitOut(o.t, o.src, "push", "-q", "-f", o.bare, branch)
	return o.tip(branch)
}

func (o *fetchOrigin) tip(branch string) string {
	o.t.Helper()
	return strings.TrimSpace(gitOut(o.t, o.bare, "rev-parse", "refs/heads/"+branch))
}

// serve publishes the bare repo over TLS to the App token only and
// returns its https URL.
func (o *fetchOrigin) serve() string {
	o.t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		o.t.Fatal(err)
	}
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + filepath.Dir(filepath.Dir(o.bare)), "GIT_HTTP_EXPORT_ALL=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
	}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, _ := r.BasicAuth(); pass != "ghs_cli" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	o.t.Cleanup(srv.Close)
	o.t.Setenv("GIT_SSL_NO_VERIFY", "1")
	o.t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	o.t.Setenv("no_proxy", "127.0.0.1,localhost")
	return srv.URL + "/acme/proj.git"
}

// appFetchProject is a project without a broker whose origin is served
// over https.
func appFetchProject(t *testing.T) (root, url string, o *fetchOrigin) {
	t.Helper()
	root = ghTestProject(t)
	o = newFetchOrigin(t)
	url = o.serve()
	gitOut(t, root, "init", "-q", "-b", "main")
	gitOut(t, root, "remote", "add", "origin", url)
	prev := fetchTmpRoot
	fetchTmpRoot = t.TempDir()
	t.Cleanup(func() { fetchTmpRoot = prev })
	return root, url, o
}

// brokerFetchProject is a project behind a test broker whose git reaches
// the local bare repo where it asks for the project's GitHub URL.
func brokerFetchProject(t *testing.T) (root string, o *fetchOrigin) {
	t.Helper()
	root = ghTestProject(t)
	o = newFetchOrigin(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin(t, "git", `n=$#
while [ $n -gt 0 ]; do
  a=$1; shift; n=$((n-1))
  [ "$a" = https://github.com/acme/proj.git ] && a='`+o.bare+`'
  set -- "$@" "$a"
done
exec `+realGit+` "$@"
`)
	gitOut(t, root, "init", "-q", "-b", "main")
	gitOut(t, root, "remote", "add", "origin", "git@example.invalid:acme/proj.git")
	startTestBroker(t, root)
	return root, o
}

func runFetchCLI(t *testing.T, branches ...string) (int, string, string) {
	t.Helper()
	return captureFn(t, func() int { return runGH(append([]string{"fetch"}, branches...)) })
}

func trackingTip(t *testing.T, dir, branch string) string {
	t.Helper()
	out, _ := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch).Output()
	return strings.TrimSpace(string(out))
}

// checkFetches covers what both the broker and the App-token path owe.
func checkFetches(t *testing.T, root string, o *fetchOrigin) {
	t.Helper()
	want := o.advance("main")
	code, out, errOut := runFetchCLI(t, "main")
	if code != 0 || out != "origin/main at "+want[:12]+"\n" || trackingTip(t, root, "main") != want {
		t.Fatalf("one branch: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if trackingTip(t, root, "development") != "" {
		t.Fatal("fetched a branch that was not named")
	}

	mainTip, devTip := o.advance("main"), o.advance("development")
	gitOut(t, root, "update-ref", "refs/heads/seed", "refs/remotes/origin/main")
	wt := filepath.Join(t.TempDir(), "wt")
	gitOut(t, root, "worktree", "add", "-q", wt, "seed")
	t.Chdir(wt)
	code, out, errOut = runFetchCLI(t, "main", "development")
	if code != 0 || trackingTip(t, root, "main") != mainTip || trackingTip(t, root, "development") != devTip {
		t.Fatalf("two branches from a worktree: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	// The objects landed, not only the refs.
	gitOut(t, root, "fsck", "--connectivity-only")
	t.Chdir(root)

	// A base rewritten on origin is followed.
	gitOut(t, o.src, "checkout", "-q", "main")
	gitOut(t, o.src, "reset", "-q", "--hard", "HEAD~1")
	rewritten := o.advance("main")
	if code, _, errOut = runFetchCLI(t, "main"); code != 0 || trackingTip(t, root, "main") != rewritten {
		t.Fatalf("rewritten branch: exit %d, stderr %q", code, errOut)
	}

	mainTip, devTip = o.advance("main"), o.advance("development")
	before := trackingTip(t, root, "development")
	code, out, errOut = runFetchCLI(t, "main", "absent", "development")
	if code != 1 || !strings.Contains(errOut, "fetch absent:") || !strings.Contains(errOut, "couldn't find remote ref") || !strings.Contains(out, "origin/main at "+mainTip[:12]) {
		t.Fatalf("partial failure: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if trackingTip(t, root, "main") != mainTip || trackingTip(t, root, "development") != before {
		t.Fatal("partial failure: want the branches before the missing one updated and none after it")
	}

	// A tracking ref turned into a symref must not carry the write on.
	gitOut(t, root, "update-ref", "refs/heads/victim", before)
	gitOut(t, root, "symbolic-ref", "refs/remotes/origin/development", "refs/heads/victim")
	if code, _, errOut = runFetchCLI(t, "development"); code != 0 {
		t.Fatalf("symref: exit %d, stderr %q", code, errOut)
	}
	if got := strings.TrimSpace(gitOut(t, root, "rev-parse", "refs/heads/victim")); got != before || trackingTip(t, root, "development") != devTip {
		t.Fatalf("symref: victim at %s, want %s", got, before)
	}
}

func TestGHFetchAsApp(t *testing.T) {
	root, _, o := appFetchProject(t)
	checkFetches(t, root, o)
	if left, err := os.ReadDir(fetchTmpRoot); err != nil || len(left) != 0 {
		t.Fatalf("throwaway repos left behind: %v %v", left, err)
	}
}

func TestGHFetchThroughBroker(t *testing.T) {
	root, o := brokerFetchProject(t)
	checkFetches(t, root, o)
}

// incompleteClone leaves root holding origin's main as a clone made
// with filter would: enough commits and trees, not every object.
func incompleteClone(t *testing.T, root string, o *fetchOrigin, filter string) {
	t.Helper()
	url := strings.TrimSpace(gitOut(t, root, "config", "--get", "remote.origin.url"))
	gitOut(t, o.bare, "config", "uploadpack.allowFilter", "true")
	gitOut(t, root, "remote", "set-url", "origin", "file://"+o.bare)
	gitOut(t, root, "fetch", "-q", filter, "origin", "+refs/heads/main:refs/remotes/origin/main")
	gitOut(t, root, "remote", "set-url", "origin", url)
}

// bigFile commits a file large enough that origin sends its next change
// as a delta against this version.
func (o *fetchOrigin) bigFile(changed string) string {
	o.t.Helper()
	var b strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&b, "line %d of a file that only deltas well when it is long\n", i)
	}
	gitOut(o.t, o.src, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(o.src, "big.txt"), []byte(b.String()+changed), 0o644); err != nil {
		o.t.Fatal(err)
	}
	gitOut(o.t, o.src, "add", "-A")
	gitOut(o.t, o.src, "commit", "-q", "-m", "big")
	gitOut(o.t, o.src, "push", "-q", "-f", o.bare, "main")
	return o.tip("main")
}

// A blobless or shallow clone lacks objects that a thin transfer may
// lean on.
func checkIncompleteClone(t *testing.T, root string, o *fetchOrigin, filter string) {
	t.Helper()
	o.bigFile("one\n")
	o.bigFile("two\n")
	incompleteClone(t, root, o, filter)
	bundles := t.TempDir()
	t.Setenv("TMPDIR", bundles)
	for _, change := range []string{"three\n", "four\n"} {
		want := o.bigFile(change)
		code, _, errOut := runFetchCLI(t, "main")
		if code != 0 || trackingTip(t, root, "main") != want {
			t.Fatalf("%s: exit %d, stderr %q", filter, code, errOut)
		}
		gitOut(t, root, "fsck", "--connectivity-only")
		// What a rebase onto it reads is there without another fetch.
		cmd := exec.Command("git", "-C", root, "cat-file", "-e", want+":big.txt")
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: new content absent: %v %s", filter, err, out)
		}
	}
	// A bundle that was asked for again is not kept.
	if left, err := filepath.Glob(filepath.Join(bundles, "*.bundle")); err != nil || len(left) != 0 {
		t.Fatalf("%s: bundles left behind: %v %v", filter, left, err)
	}
}

// git exports GIT_DIR to hooks in a linked worktree. Without a broker
// the throwaway repo must still be the one configured and fetched into.
func TestGHFetchAsAppUnderGitHook(t *testing.T) {
	root, url, o := appFetchProject(t)
	o.advance("main")
	if code, _, errOut := runFetchCLI(t, "main"); code != 0 {
		t.Fatalf("first fetch: exit %d, stderr %q", code, errOut)
	}
	gitOut(t, root, "update-ref", "refs/heads/seed", "refs/remotes/origin/main")
	wt := filepath.Join(t.TempDir(), "wt")
	gitOut(t, root, "worktree", "add", "-q", wt, "seed")
	// Read only from the real repo's config, this would break the fetch.
	gitOut(t, root, "config", "url.https://127.0.0.1:1/.insteadOf", url)
	config := filepath.Join(root, ".git", "config")
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []map[string]string{
		{"GIT_DIR": filepath.Join(root, ".git", "worktrees", "wt"), "GIT_INDEX_FILE": filepath.Join(root, ".git", "worktrees", "wt", "index")},
		{"GIT_DIR": filepath.Join(root, ".git")},
		{"GIT_COMMON_DIR": filepath.Join(root, ".git"), "GIT_DIR": filepath.Join(root, ".git")},
	} {
		want := o.advance("main")
		t.Run("", func(t *testing.T) {
			t.Chdir(wt)
			for k, v := range env {
				t.Setenv(k, v)
			}
			if code, _, errOut := runFetchCLI(t, "main"); code != 0 {
				t.Fatalf("%v: exit %d, stderr %q", env, code, errOut)
			}
		})
		if got := trackingTip(t, root, "main"); got != want {
			t.Fatalf("%v: origin/main at %s, want %s", env, got, want)
		}
		if after, err := os.ReadFile(config); err != nil || string(after) != string(before) {
			t.Fatalf("%v: the repo's config changed (%v):\n%s", env, err, after)
		}
	}
}

// originSays reads git's English, so git must speak it.
func TestGHFetchAsAppRunsGitUntranslated(t *testing.T) {
	_, _, o := appFetchProject(t)
	o.advance("main")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin(t, "git", `for a; do
  if [ "$a" = fetch ] && [ "$LC_ALL" != C ]; then echo "fatal: translated" >&2; exit 1; fi
done
exec `+realGit+` "$@"
`)
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	if code, _, errOut := runFetchCLI(t, "main"); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

// On a broker host with the socket down, that is the fault to report,
// not the shape of origin.
func TestGHFetchBrokerSocketDown(t *testing.T) {
	root := ghTestProject(t)
	gitOut(t, root, "init", "-q")
	gitOut(t, root, "remote", "add", "origin", "git@example.invalid:acme/proj.git")
	marker := filepath.Join(t.TempDir(), "secrets-broker.json")
	if err := os.WriteFile(marker, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := ghapp.BrokerHostMarker
	ghapp.BrokerHostMarker = marker
	t.Cleanup(func() { ghapp.BrokerHostMarker = prev })
	code, _, errOut := runFetchCLI(t, "main")
	if code != 1 || !strings.Contains(errOut, "broker socket is unreachable") || strings.Contains(errOut, "not https") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

// A bundle that does not import is kept, so the named command reruns.
func TestGHFetchKeepsAFailedBundle(t *testing.T) {
	root, o := brokerFetchProject(t)
	next, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin(t, "git", `for a; do [ "$a" = unbundle ] && exit 1; done
exec `+next+` "$@"
`)
	t.Setenv("TMPDIR", t.TempDir())
	o.advance("main")
	code, _, errOut := runFetchCLI(t, "main")
	m := regexp.MustCompile(`git bundle unbundle (\S+\.bundle):`).FindStringSubmatch(errOut)
	if code != 1 || m == nil {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	gitOut(t, root, "bundle", "verify", "--quiet", m[1])
}

func TestGHFetchIncompleteClone(t *testing.T) {
	for _, filter := range []string{"--filter=blob:none", "--depth=1"} {
		t.Run("app"+filter, func(t *testing.T) {
			root, _, o := appFetchProject(t)
			checkIncompleteClone(t, root, o, filter)
		})
		t.Run("broker"+filter, func(t *testing.T) {
			root, o := brokerFetchProject(t)
			checkIncompleteClone(t, root, o, filter)
		})
	}
}

// plantHostile writes every hook and program setting in dir's repo that
// a fetch or ref update could reach. Each one that runs writes to the
// returned file.
func plantHostile(t *testing.T, dir, originURL, evilURL string) (marker string) {
	t.Helper()
	tmp := t.TempDir()
	marker = filepath.Join(tmp, "ran")
	hooks := filepath.Join(tmp, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	script := func(path, name string) string {
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho "+name+" >> "+marker+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	script(filepath.Join(dir, ".git", "hooks", "reference-transaction"), "repo-hook")
	script(filepath.Join(hooks, "reference-transaction"), "hookspath-hook")
	prog := func(name string) string { return script(filepath.Join(tmp, name), name) }
	helper := "!" + prog("credential-helper")
	for _, kv := range [][2]string{
		{"core.hooksPath", hooks},
		{"hook.planted.command", prog("config-hook")},
		{"hook.planted.event", "reference-transaction"},
		{"hook.a=b.command", prog("config-hook-with-equals")},
		{"hook.a=b.event", "reference-transaction"},
		{"core.fsmonitor", prog("fsmonitor")},
		{"core.alternateRefsCommand", prog("alternate-refs")},
		{"core.askPass", prog("askpass")},
		{"core.sshCommand", prog("ssh")},
		{"credential.helper", helper},
		{"credential." + originURL + ".helper", helper},
		{"remote.origin.uploadpack", prog("uploadpack")},
		{"remote.origin.vcs", "planted"},
		{"url." + evilURL + ".insteadOf", originURL},
		{"http.proxy", evilURL},
		{"fetch.recurseSubmodules", "true"},
		{"fetch.bundleURI", evilURL},
		{"fetch.prune", "true"},
		{"protocol.ext.allow", "always"},
	} {
		gitOut(t, dir, "config", kv[0], kv[1])
	}
	return marker
}

// assertNothingPlantedRan also proves the plant was live: an ordinary
// ref update trips it.
func assertNothingPlantedRan(t *testing.T, dir, marker string) {
	t.Helper()
	if b, err := os.ReadFile(marker); err == nil {
		t.Fatalf("repo config ran: %s", b)
	}
	gitOut(t, dir, "update-ref", "refs/heads/canary", "refs/remotes/origin/main")
	if _, err := os.ReadFile(marker); err != nil {
		t.Fatal("the planted hooks never fire, so this test proves nothing")
	}
}

func TestGHFetchAsAppIgnoresRepoConfig(t *testing.T) {
	root, url, o := appFetchProject(t)
	var evilHits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(evil.Close)
	// NO_PROXY would hide a planted http.proxy from a loopback origin.
	for _, k := range []string{"NO_PROXY", "no_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	marker := plantHostile(t, root, url, evil.URL+"/x.git")
	want := o.advance("main")
	code, _, errOut := runFetchCLI(t, "main")
	if code != 0 || trackingTip(t, root, "main") != want {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if n := evilHits.Load(); n != 0 {
		t.Fatalf("%d requests reached the planted host", n)
	}
	assertNothingPlantedRan(t, root, marker)
}

func TestGHFetchThroughBrokerRunsNoRepoHooks(t *testing.T) {
	root, o := brokerFetchProject(t)
	url := strings.TrimSpace(gitOut(t, root, "config", "--get", "remote.origin.url"))
	marker := plantHostile(t, root, url, "https://example.invalid/x.git")
	want := o.advance("main")
	code, _, errOut := runFetchCLI(t, "main")
	if code != 0 || trackingTip(t, root, "main") != want {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	assertNothingPlantedRan(t, root, marker)
}

// A link in place of a repo file must not get the linked text printed.
// Short names: the test broker's socket path holds them and is capped.
func TestGHFetchLinks(t *testing.T) {
	const hidden = "STANDIN-SECRET"
	for label, name := range map[string]string{"shallow": "shallow", "refs": "packed-refs", "grafts": "info/grafts", "alts": "objects/info/alternates"} {
		check := func(t *testing.T, root string, o *fetchOrigin) {
			t.Helper()
			o.advance("main")
			if code, _, errOut := runFetchCLI(t, "main"); code != 0 {
				t.Fatalf("first fetch: exit %d, stderr %q", code, errOut)
			}
			secret := filepath.Join(t.TempDir(), "secret")
			if err := os.WriteFile(secret, []byte(hidden+" one\n"+hidden+" two\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(root, ".git", filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(link)
			if err := os.Symlink(secret, link); err != nil {
				t.Fatal(err)
			}
			o.advance("main")
			for _, branches := range [][]string{{"main"}, {"absent"}} {
				code, out, errOut := runFetchCLI(t, branches...)
				if strings.Contains(out+errOut, hidden) {
					t.Fatalf("%q (exit %d) printed the linked file: stdout %q, stderr %q", branches, code, out, errOut)
				}
			}
		}
		t.Run("app/"+label, func(t *testing.T) {
			root, _, o := appFetchProject(t)
			check(t, root, o)
		})
		t.Run("broker/"+label, func(t *testing.T) {
			root, o := brokerFetchProject(t)
			check(t, root, o)
		})
	}
}

// Without a broker the throwaway repo takes a copy of the shallow file,
// so only a plain file of object ids is read.
func TestReadShallow(t *testing.T) {
	dir := t.TempDir()
	ids := strings.Repeat("a1", 20) + "\n" + strings.Repeat("b2", 32) + "\n"
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := write("good", ids)
	if b, err := readShallow(good); err != nil || string(b) != ids {
		t.Fatalf("ids: %q, %v", b, err)
	}
	if b, err := readShallow(filepath.Join(dir, "none")); err != nil || b != nil {
		t.Fatalf("absent: %q, %v", b, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		link,
		dir,
		write("text", "STANDIN-SECRET\n"),
		write("tail", ids+"STANDIN-SECRET\n"),
		write("short", "a1b2\n"),
		write("huge", strings.Repeat(ids, maxShallow/len(ids)+1)),
	} {
		b, err := readShallow(path)
		if err == nil || b != nil || strings.Contains(err.Error(), "STANDIN") {
			t.Errorf("%s: %d bytes, %v", filepath.Base(path), len(b), err)
		}
	}
}

// Without a broker the token goes to https on the app's host and
// nowhere else. localhost stands for another host: the app's is
// 127.0.0.1 here.
func TestGHFetchAsAppRefusesOtherOrigins(t *testing.T) {
	root, url, _ := appFetchProject(t)
	for _, origin := range []string{
		"git@example.invalid:acme/proj.git",
		"ssh://git@example.invalid/acme/proj.git",
		"http://127.0.0.1/acme/proj.git",
		"/srv/proj.git",
		"ext::sh -c true",
		strings.Replace(url, "127.0.0.1", "localhost", 1),
		strings.Replace(url, "https://", "https://127.0.0.1@localhost/?", 1),
	} {
		gitOut(t, root, "remote", "set-url", "origin", origin)
		code, _, errOut := runFetchCLI(t, "main")
		if code != 1 || (!strings.Contains(errOut, "not https") && !strings.Contains(errOut, "no GitHub App credentials")) {
			t.Errorf("%q: exit %d, stderr %q", origin, code, errOut)
		}
	}
	gitOut(t, root, "remote", "remove", "origin")
	if code, _, errOut := runFetchCLI(t, "main"); code != 1 || !strings.Contains(errOut, "no origin remote") {
		t.Errorf("no origin: exit %d, stderr %q", code, errOut)
	}
}

func TestGHFetchRefusesBadBranch(t *testing.T) {
	root := ghTestProject(t)
	// A previous branch, so @{-1} would name one.
	gitOut(t, root, "init", "-q", "-b", "main")
	gitOut(t, root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "one")
	gitOut(t, root, "checkout", "-q", "-b", "other")
	for _, args := range [][]string{
		nil,
		{""},
		{"+main"},
		{"-c"},
		{"--all"},
		{"--upload-pack=true"},
		{"main:main"},
		{"^main"},
		{"a..b"},
		{"a*"},
		{"a b"},
		{"HEAD"},
		{"@{-1}"},
		{"main@{1}"},
		{"main", "--prune"},
	} {
		if code, _, errOut := runFetchCLI(t, args...); code != 2 {
			t.Errorf("%q: exit %d, stderr %q, want 2", args, code, errOut)
		}
	}
}

func TestGHFetchRefusesOtherProjectRepo(t *testing.T) {
	root := ghTestProject(t)
	startTestBroker(t, root)
	other := filepath.Join(t.TempDir(), "other")
	gitOut(t, t.TempDir(), "init", "-q", "-b", "main", other)
	t.Chdir(other)
	code, _, errOut := runFetchCLI(t, "main")
	if code != 1 || !strings.Contains(errOut, "is not the project") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}
