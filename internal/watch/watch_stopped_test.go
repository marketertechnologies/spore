package watch

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	feRepo = "marketertechnologies/marketer-frontend"
	beRepo = "marketertechnologies/marketer"
)

const stoppedToml = "enabled = true\nchecks = [\"cypress\", \"e2e\"]\n" +
	"stopped_context = \"one-click-release / stopped\"\n" +
	"stopped_repos = [\"" + feRepo + "\", \"" + beRepo + "\"]\n"

// stoppedScript is a fake gh. The project's own `pr list` (no --repo) has no
// PRs. `pr list --repo R` answers $DIR/prs-<R with / as _>, default none.
// `api repos/R/commits/SHA/status` answers $DIR/status-SHA, default no
// statuses. Every invocation is appended to $DIR/calls.
func stoppedScript(dir string) string {
	return `
echo "$*" >> ` + dir + `/calls
if [ "$1" = api ]; then
  sha=$(echo "$2" | sed 's#.*/commits/##; s#/status$##')
  if [ -f ` + dir + `/status-$sha ]; then cat ` + dir + `/status-$sha; else echo '{"state":"pending","statuses":[],"sha":"'$sha'","total_count":0}'; fi
  exit 0
fi
repo=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--repo" ]; then repo="$a"; fi
  prev="$a"
done
case "$2" in
list)
  f=` + dir + `/prs-$(echo "$repo" | tr / _)
  if [ -n "$repo" ] && [ -f "$f" ]; then cat "$f"; else echo '[]'; fi ;;
checks) echo '[]' ;;
esac`
}

func setupStopped(t *testing.T, toml string) (dir, root string, tells *[]told, tell func(string, string) error) {
	t.Helper()
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	writeWatchToml(t, cfgDir, "proj", toml)
	dir = t.TempDir()
	fakeGH(t, stoppedScript(dir))
	var got []told
	return dir, t.TempDir(), &got, func(slug, msg string) error {
		got = append(got, told{slug, msg})
		return nil
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setPRs(t *testing.T, dir, repo, body string) {
	writeFile(t, filepath.Join(dir, "prs-"+strings.ReplaceAll(repo, "/", "_")), body)
}

func releasePR(repo string, n int, branch, sha string) string {
	return `[{"number":` + itoa(n) + `,"headRefName":"` + branch + `","headRefOid":"` + sha +
		`","isDraft":false,"url":"https://github.com/` + repo + `/pull/` + itoa(n) + `"}]`
}

func itoa(n int) string { return strconv.Itoa(n) }

// statusJSON follows the real combined-status shape of
// GET repos/{r}/commits/{sha}/status (fetched live 2026-12-12; no stopped
// status existed on any reachable release head, so the entry fields come
// from a real status and only the values are the gate's).
func statusJSON(sha, state, context, desc, url string) string {
	return `{"state":"failure","statuses":[{"avatar_url":"https://avatars.githubusercontent.com/in/15368?v=4","context":"` + context +
		`","created_at":"2026-12-12T11:59:11Z","description":"` + desc + `","id":61402459802,"node_id":"SC_kwDOAToIks8AAAAOS98umg","state":"` + state +
		`","target_url":"` + url + `","updated_at":"2026-12-12T11:59:11Z","url":"https://api.github.com/repos/o/r/statuses/` + sha +
		`"}],"sha":"` + sha + `","total_count":1}`
}

const (
	stopCtx  = "one-click-release / stopped"
	feDesc   = "marketer-frontend / Playwright e2e failed"
	gateRun  = "https://github.com/marketertechnologies/marketer/actions/runs/555"
	gateRun2 = "https://github.com/marketertechnologies/marketer/actions/runs/556"
)

func runOK(t *testing.T, root string, tell func(string, string) error) Report {
	t.Helper()
	rep, err := Run(root, "proj", false, tell)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func mustMention(t *testing.T, msg string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(msg, w) {
			t.Fatalf("alert missing %q:\n%s", w, msg)
		}
	}
}

// Scenario 1.
func TestStoppedOnFrontendReleasePRAlertsOnce(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, stoppedToml)
	setPRs(t, dir, feRepo, releasePR(feRepo, 4, "release/v1.195.0", "fesha"))
	writeFile(t, filepath.Join(dir, "status-fesha"), statusJSON("fesha", "failure", stopCtx, feDesc, gateRun))
	rep := runOK(t, root, tell)
	if rep.Alerts != 1 || len(*tells) != 1 {
		t.Fatalf("want exactly 1 alert, got %+v / %v", rep, *tells)
	}
	if (*tells)[0].slug != "coordinator" {
		t.Fatalf("told %q, want coordinator", (*tells)[0].slug)
	}
	mustMention(t, (*tells)[0].msg, feRepo, "#4", feDesc, gateRun)
}

// Scenario 2: a frontend-caused stop can land on the backend release PR.
func TestStoppedOnBackendReleasePRAlertsOnce(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, stoppedToml)
	setPRs(t, dir, beRepo, releasePR(beRepo, 8, "release/v1.413.0", "besha"))
	writeFile(t, filepath.Join(dir, "status-besha"), statusJSON("besha", "failure", stopCtx, feDesc, gateRun))
	rep := runOK(t, root, tell)
	if rep.Alerts != 1 || len(*tells) != 1 {
		t.Fatalf("want exactly 1 alert, got %+v / %v", rep, *tells)
	}
	mustMention(t, (*tells)[0].msg, beRepo, "#8", feDesc, gateRun)
}

// Scenario 3.
func TestStoppedSameStatusNextTickIsSilent(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, stoppedToml)
	setPRs(t, dir, feRepo, releasePR(feRepo, 4, "release/v1.195.0", "fesha"))
	writeFile(t, filepath.Join(dir, "status-fesha"), statusJSON("fesha", "failure", stopCtx, feDesc, gateRun))
	runOK(t, root, tell)
	rep := runOK(t, root, tell)
	if len(*tells) != 1 || rep.Alerts != 0 {
		t.Fatalf("second tick must be silent, got %+v / %d tells", rep, len(*tells))
	}
}

// Scenario 4.
func TestStoppedNewHeadOrDescriptionAlertsAgain(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, stoppedToml)
	setPRs(t, dir, feRepo, releasePR(feRepo, 4, "release/v1.195.0", "sha1"))
	writeFile(t, filepath.Join(dir, "status-sha1"), statusJSON("sha1", "failure", stopCtx, feDesc, gateRun))
	runOK(t, root, tell)

	const desc2 = "marketer / production deploy failure"
	writeFile(t, filepath.Join(dir, "status-sha1"), statusJSON("sha1", "failure", stopCtx, desc2, gateRun2))
	runOK(t, root, tell)
	if len(*tells) != 2 {
		t.Fatalf("changed description must alert again, got %d tells", len(*tells))
	}
	mustMention(t, (*tells)[1].msg, desc2, gateRun2)

	setPRs(t, dir, feRepo, releasePR(feRepo, 4, "release/v1.195.0", "sha2"))
	writeFile(t, filepath.Join(dir, "status-sha2"), statusJSON("sha2", "failure", stopCtx, desc2, gateRun2))
	runOK(t, root, tell)
	if len(*tells) != 3 {
		t.Fatalf("new head sha must alert again, got %d tells", len(*tells))
	}
}

// Scenario 5.
func TestStoppedAbsentOnReleasePRsNoAlert(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, stoppedToml)
	setPRs(t, dir, feRepo, releasePR(feRepo, 4, "release/v1.195.0", "fesha"))
	setPRs(t, dir, beRepo, releasePR(beRepo, 8, "release/v1.413.0", "besha"))
	writeFile(t, filepath.Join(dir, "status-besha"),
		statusJSON("besha", "success", "one-click-release / frontend", "green", gateRun))
	runOK(t, root, tell)
	if len(*tells) != 0 {
		t.Fatalf("want no alert, got %v", *tells)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	for _, sha := range []string{"fesha", "besha"} {
		if n := strings.Count(string(calls), "commits/"+sha+"/status"); n != 1 {
			t.Fatalf("want one statuses call for %s per tick, got %d:\n%s", sha, n, calls)
		}
	}
}

// Scenario 6.
func TestStoppedOnNonReleasePRIgnored(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, stoppedToml)
	other := strings.TrimSuffix(releasePR(feRepo, 5, "feature/release-notes", "xsha"), "]")
	rel := strings.TrimPrefix(releasePR(feRepo, 4, "release/v1.195.0", "fesha"), "[")
	setPRs(t, dir, feRepo, other+","+rel)
	writeFile(t, filepath.Join(dir, "status-xsha"), statusJSON("xsha", "failure", stopCtx, "not a release", gateRun))
	writeFile(t, filepath.Join(dir, "status-fesha"), statusJSON("fesha", "failure", stopCtx, feDesc, gateRun))
	runOK(t, root, tell)
	if len(*tells) != 1 || strings.Contains((*tells)[0].msg, "not a release") {
		t.Fatalf("want only the release PR alert, got %v", *tells)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "xsha") {
		t.Fatalf("non-release head must not be fetched:\n%s", calls)
	}
}

// Scenario 7: without the new keys nothing new is fetched. This guards a
// regression and passed before the feature existed; it is not a red test.
func TestStoppedKeysAbsentMakesNoNewCalls(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, "enabled = true\nchecks = [\"e2e\"]\n")
	setPRs(t, dir, feRepo, releasePR(feRepo, 4, "release/v1.195.0", "fesha"))
	writeFile(t, filepath.Join(dir, "status-fesha"), statusJSON("fesha", "failure", stopCtx, feDesc, gateRun))
	runOK(t, root, tell)
	if len(*tells) != 0 {
		t.Fatalf("want no alert, got %v", *tells)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "--repo") || strings.Contains(string(calls), "api ") {
		t.Fatalf("keys absent must add no GitHub calls, got:\n%s", calls)
	}
}

// The quoted-boolean lesson: stopped keys parse quoted, bare-list, or
// with a trailing comment.
func TestLoadConfigStoppedKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	writeWatchToml(t, dir, "proj", "enabled = true\n"+
		"stopped_context = 'one-click-release / stopped' # gate\n"+
		"stopped_repos = [\"a/b\", 'c/d']\n")
	cfg, err := LoadConfig("proj")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.StoppedContext != stopCtx ||
		len(cfg.StoppedRepos) != 2 || cfg.StoppedRepos[1] != "c/d" {
		t.Fatalf("bad parse: %+v", cfg)
	}
}

// A transient statuses error must keep the alerted key, so the same stop
// does not re-alert once the call recovers.
func TestStoppedTransientErrorKeepsDedup(t *testing.T) {
	dir, root, tells, tell := setupStopped(t, stoppedToml)
	setPRs(t, dir, feRepo, releasePR(feRepo, 4, "release/v1.195.0", "fesha"))
	status := statusJSON("fesha", "failure", stopCtx, feDesc, gateRun)
	writeFile(t, filepath.Join(dir, "status-fesha"), status)
	runOK(t, root, tell)
	writeFile(t, filepath.Join(dir, "status-fesha"), "not json")
	_, _ = Run(root, "proj", false, tell)
	writeFile(t, filepath.Join(dir, "status-fesha"), status)
	runOK(t, root, tell)
	if len(*tells) != 1 {
		t.Fatalf("want the one original alert only, got %v", *tells)
	}
}
