package brief

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/task"
)

var testNow = time.Date(2030, 3, 5, 10, 0, 0, 0, time.FixedZone("test", 2*3600))

type host struct {
	t        *testing.T
	state    string
	roots    string
	sessions []string
	listErr  error
	inTmux   bool
}

func newHost(t *testing.T) *host {
	t.Helper()
	dir := t.TempDir()
	h := &host{t: t, state: filepath.Join(dir, "state"), roots: filepath.Join(dir, "projects")}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", h.state)
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", "")
	return h
}

func (h *host) write(path, body string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

// project registers name as a project with a ledger and returns its root.
func (h *host) project(name string) string {
	h.t.Helper()
	root := filepath.Join(h.roots, name)
	h.must(os.MkdirAll(filepath.Join(root, "tasks"), 0o755))
	events.NoteRoot(name, root)
	h.event(name, events.Event{Kind: events.CoordinatorSpawn, TS: testNow.Add(-72 * time.Hour)})
	return root
}

func (h *host) event(project string, e events.Event) {
	h.t.Helper()
	h.must(events.Append(project, e))
}

func (h *host) taskFile(root, slug, status, loop string) {
	h.t.Helper()
	body := "---\nstatus: " + status + "\nslug: " + slug + "\ntitle: " + slug + "\n"
	if loop != "" {
		body += "loop: " + loop + "\n"
	}
	h.write(filepath.Join(root, "tasks", slug+".md"), body+"---\n")
}

// rounds writes n engineer responses and, per verdict, one reviewer A
// verdict.
func (h *host) rounds(root, slug string, engineer int, verdicts ...string) {
	h.t.Helper()
	for r := 1; r <= engineer; r++ {
		h.must(task.WriteEngineerResponse(root, slug, r, task.EngineerResponse{}))
	}
	for i, v := range verdicts {
		rev := task.Review{Verdict: v, Summary: "s"}
		if v == task.VerdictRequestChanges {
			rev.Comments = []task.ReviewComment{{Severity: "high", Category: "correctness", Text: "t", Reason: "r", Trigger: "g"}}
		}
		h.must(task.WriteReview(root, slug, task.ReviewerA, i+1, rev))
	}
}

func (h *host) alert(name string) {
	h.t.Helper()
	h.write(filepath.Join(hooks.AlertsDir(), name), "claimed\n")
}

func (h *host) options() Options {
	return Options{
		Now:      testNow,
		Window:   12 * time.Hour,
		InTmux:   h.inTmux,
		Sessions: func() ([]string, error) { return h.sessions, h.listErr },
	}
}

func (h *host) collect(o Options) Brief {
	h.t.Helper()
	b, err := Collect(o)
	h.must(err)
	return b
}

func TestCollect(t *testing.T) {
	rc := task.VerdictRequestChanges
	cases := []struct {
		name  string
		setup func(h *host)
		// speech is the whole text, one section per line.
		speech []string
		check  func(t *testing.T, b Brief)
	}{
		{
			name:   "empty host",
			setup:  func(*host) {},
			speech: []string{"Nothing needs you.", "Nothing is running.", "No project has any spore state yet."},
		},
		{
			name: "nothing happening",
			setup: func(h *host) {
				root := h.project("web-app")
				h.taskFile(root, "later", "paused", "")
				h.write(filepath.Join(root, "tasks", "README.md"), "# tasks\n")
				h.project("tools")
				h.sessions = []string{"spore/web-app/coordinator", "spore/web-app/later", "spore/pilot/me", "scratch"}
			},
			speech: []string{"Nothing needs you.", "Nothing is running.", "2 projects are quiet."},
		},
		{
			name:   "login",
			setup:  func(h *host) { h.project("web"); h.alert("login"); h.alert("login@web") },
			speech: []string{"Needs you. The login has expired.", "Nothing else is running.", "1 project is quiet."},
			check: func(t *testing.T, b Brief) {
				want := []Need{{Kind: KindLogin}}
				if !reflect.DeepEqual(b.NeedsYou, want) {
					t.Errorf("needs = %+v", b.NeedsYou)
				}
			},
		},
		{
			name: "usage limit with reset time",
			setup: func(h *host) {
				h.project("web")
				h.alert("usage-limit")
				reset := testNow.Add(4*time.Hour + 15*time.Minute)
				h.must(hooks.SaveLimitResume("web", hooks.LimitResume{ResetAt: reset, FireAt: reset.Add(time.Minute)}))
			},
			speech: []string{"Needs you. The usage limit is reached and resets at 2:15 in the afternoon.", "Nothing else is running.", "1 project is quiet."},
		},
		{
			name: "usage limit with no reset time",
			setup: func(h *host) {
				h.project("web")
				h.alert("usage-limit@web")
			},
			speech: []string{"Needs you. The usage limit is reached, with no reset time known.", "Nothing else is running.", "1 project is quiet."},
		},
		{
			name: "usage limit resume gave up",
			setup: func(h *host) {
				h.project("web")
				h.alert("usage-limit")
				h.must(hooks.SaveLimitResume("web", hooks.LimitResume{
					ResetAt: testNow.Add(-time.Hour), FireAt: testNow.Add(-time.Hour),
					FiredAt: testNow.Add(-time.Minute), GaveUp: true,
				}))
			},
			speech: []string{"Needs you. The usage limit is reached and was due to reset at 9 in the morning, and automatic resume gave up.", "Nothing else is running.", "1 project is quiet."},
		},
		{
			name: "spent resume without a claim",
			setup: func(h *host) {
				h.project("web")
				h.must(hooks.SaveLimitResume("web", hooks.LimitResume{
					ResetAt: testNow.Add(-time.Hour), FireAt: testNow.Add(-time.Hour), FiredAt: testNow.Add(-time.Minute),
				}))
			},
			speech: []string{"Nothing needs you.", "Nothing is running.", "1 project is quiet."},
		},
		{
			name: "escalated loop",
			setup: func(h *host) {
				root := h.project("web")
				h.taskFile(root, "fix-stale-banner", "active", task.LoopRole)
				h.rounds(root, "fix-stale-banner", 3, rc, rc, rc)
				h.sessions = []string{"spore-role/web/fix-stale-banner/engineer"}
			},
			speech: []string{"Needs you. The review of fix stale banner in web is escalated.", "Nothing else is running."},
			check: func(t *testing.T, b Brief) {
				if b.QuietProjects != 0 || len(b.Running) != 0 {
					t.Errorf("quiet = %d, running = %+v", b.QuietProjects, b.Running)
				}
			},
		},
		{
			name: "crash loops",
			setup: func(h *host) {
				root := h.project("web")
				h.alert("coordinator-crash@web")
				h.taskFile(root, "add-export", "active", "")
				h.write(filepath.Join(h.state, "spore", "web", "fleet", "workers", "add-export.json"), `{"deaths":3}`)
				h.taskFile(root, "dark-mode", "active", task.LoopRole)
				h.rounds(root, "dark-mode", 1)
				h.write(filepath.Join(root, ".spore", "dark-mode", "state", "respawn-capped-reviewer-A-r0"), "")
			},
			speech: []string{
				"Needs you. The coordinator for web keeps crashing. The worker on add export in web keeps crashing. The reviewer on dark mode in web keeps crashing.",
				"Nothing else is running.",
			},
		},
		{
			name: "crash cap of an earlier round",
			setup: func(h *host) {
				root := h.project("web")
				h.taskFile(root, "dark-mode", "active", task.LoopRole)
				h.rounds(root, "dark-mode", 2, rc)
				h.write(filepath.Join(root, ".spore", "dark-mode", "state", "respawn-capped-engineer-r1"), "")
				h.write(filepath.Join(h.state, "spore", "web", "fleet", "workers", "gone.json"), `{"deaths":3}`)
			},
			speech: []string{"Nothing needs you.", "Nothing is running.", "1 project is quiet."},
		},
		{
			name: "finished inside and outside the window",
			setup: func(h *host) {
				h.project("web")
				in, out := testNow.Add(-time.Hour), testNow.Add(-13*time.Hour)
				h.event("web", events.Event{Kind: events.TaskDone, Slug: "too-old", TS: out})
				h.event("web", events.Event{Kind: events.TaskDone, Slug: "add-retry", TS: in})
				h.event("web", events.Event{Kind: events.RolePhase, Slug: "tidy-docs", Detail: "done", TS: in.Add(time.Minute)})
				h.event("web", events.Event{Kind: events.RolePhase, Slug: "reopened", Detail: "done", TS: in})
				h.event("web", events.Event{Kind: events.RolePhase, Slug: "reopened", Detail: "engineer-initial", TS: in.Add(time.Minute)})
				h.event("web", events.Event{Kind: events.RolePhase, Slug: "old-ready", Detail: "done", TS: out})
			},
			speech: []string{"Nothing needs you.", "Finished: tidy docs in web is ready for review; and add retry in web is done.", "Nothing is running."},
		},
		{
			name: "forced done over unmerged commits",
			setup: func(h *host) {
				h.project("web")
				at := testNow.Add(-time.Hour)
				h.event("web", events.Event{Kind: events.TaskDone, Slug: "old-idea", TS: at, Fields: map[string]string{"unmerged_discarded": "3"}})
				h.event("web", events.Event{Kind: events.RolePhase, Slug: "old-idea", Detail: "done", TS: at.Add(time.Minute)})
			},
			speech: []string{"Nothing needs you.", "Finished: old idea in web was closed with unmerged commits.", "Nothing is running."},
			check: func(t *testing.T, b Brief) {
				if len(b.Finished) != 1 || b.Finished[0].Outcome != OutcomeClosedUnmerged {
					t.Errorf("finished = %+v", b.Finished)
				}
			},
		},
		{
			name: "live session with a damaged task file",
			setup: func(h *host) {
				root := h.project("web")
				h.write(filepath.Join(root, "tasks", "fix.md"), "---\nstatus active\n")
				h.sessions = []string{"spore/web/fix"}
			},
			speech: []string{"Nothing needs you.", "I could not read all the state of web.", "Running: fix in web, with a worker."},
		},
		{
			name: "review held on the engineer check",
			setup: func(h *host) {
				root := h.project("web")
				h.write(filepath.Join(root, "spore.toml"), "[fleet.roles.engineer]\ncheck = \"just check\"\n")
				h.taskFile(root, "dark-mode", "active", task.LoopRole)
				h.rounds(root, "dark-mode", 1)
				h.sessions = []string{"spore-role/web/dark-mode/engineer"}
			},
			speech: []string{"Nothing needs you.", "Running: dark mode in web, waiting on the engineer check before first review round 1."},
			check: func(t *testing.T, b Brief) {
				if len(b.Running) != 1 || !b.Running[0].HeldOnCheck {
					t.Errorf("running = %+v", b.Running)
				}
			},
		},
		{
			name: "ticket keys of the configured tracker",
			setup: func(h *host) {
				root := h.project("web")
				h.write(filepath.Join(root, "spore.toml"), "[matter.linear]\nteam = \"HK\"\n")
				h.event("web", events.Event{Kind: events.TaskDone, Slug: "hk-761-drop-stale-error", TS: testNow.Add(-time.Hour)})
			},
			speech: []string{"Nothing needs you.", "Finished: drop stale error in web is done.", "Nothing is running."},
		},
		{
			name: "projects that would sound alike",
			setup: func(h *host) {
				for _, p := range []string{"acme-web-api", "acme-web-api_nb"} {
					h.must(os.RemoveAll(h.project(p)))
				}
			},
			speech: []string{"Nothing needs you.", "I could not read all the state of acme web api and acme web api nb.", "Nothing is running."},
		},
		{
			name: "crash record under a live session",
			setup: func(h *host) {
				root := h.project("web")
				h.taskFile(root, "add-export", "active", "")
				h.write(filepath.Join(h.state, "spore", "web", "fleet", "workers", "add-export.json"), `{"deaths":3}`)
				h.taskFile(root, "dark-mode", "active", task.LoopRole)
				h.rounds(root, "dark-mode", 1)
				h.write(filepath.Join(root, ".spore", "dark-mode", "state", "respawn-capped-reviewer-A-r0"), "")
				h.sessions = []string{"spore/web/add-export", "spore-role/web/dark-mode/reviewer-A"}
			},
			speech: []string{"Nothing needs you.", "Running: add export in web, with a worker; and dark mode in web, in first review round 1."},
		},
		{
			name: "running with phase and round",
			setup: func(h *host) {
				root := h.project("web")
				h.taskFile(root, "dark-mode", "active", task.LoopRole)
				h.rounds(root, "dark-mode", 2, rc)
				h.taskFile(root, "add-export", "active", "")
				h.sessions = []string{
					"spore/web/add-export",
					"spore-role/web/dark-mode/engineer", "spore-role/web/dark-mode/reviewer-A",
				}
			},
			speech: []string{"Nothing needs you.", "Running: add export in web, with a worker; and dark mode in web, in first review round 2."},
			check: func(t *testing.T, b Brief) {
				want := []Run{
					{Project: "web", Task: "add-export", Type: TypeWorker},
					{Project: "web", Task: "dark-mode", Type: TypeRoleLoop, Phase: "review-A", Reviewer: "A", ReviewerRound: 2},
				}
				if !reflect.DeepEqual(b.Running, want) {
					t.Errorf("running = %+v", b.Running)
				}
			},
		},
		{
			name: "tmux unreachable",
			setup: func(h *host) {
				root := h.project("web")
				h.project("tools")
				h.taskFile(root, "add-export", "active", "")
				h.listErr = errors.New("tmux list-sessions: permission denied")
			},
			speech: []string{"Nothing needs you.", "I cannot reach tmux, so I do not know what is running.", "1 project is quiet."},
			check: func(t *testing.T, b Brief) {
				if b.SessionsKnown {
					t.Error("sessions reported as known")
				}
			},
		},
		{
			name:   "tmux socket masked",
			setup:  func(h *host) { h.project("web"); h.inTmux = true },
			speech: []string{"Nothing needs you.", "I cannot reach tmux, so I do not know what is running.", "1 project is quiet."},
		},
		{
			name: "corrupt projects",
			setup: func(h *host) {
				root := h.project("bad-history")
				h.write(filepath.Join(h.state, "spore", "bad-history", events.FileName), "{not json\n")
				h.taskFile(root, "kept", "active", "")

				h.event("no-root", events.Event{Kind: events.TaskStart, Slug: "x"})
				h.project("gone")
				h.must(os.RemoveAll(filepath.Join(h.roots, "gone")))

				root = h.project("bad-task")
				h.write(filepath.Join(root, "tasks", "broken.md"), "---\nstatus active\n")

				root = h.project("bad-role")
				h.taskFile(root, "loop", "active", task.LoopRole)
				h.write(task.EngineerResponsePath(root, "loop", 1), "{")

				h.project("bad-limit")
				h.write(filepath.Join(h.state, "spore", "coordinator", "bad-limit", "limit-resume.json"), "{")

				root = h.project("bad-worker")
				h.taskFile(root, "w", "active", "")
				h.write(filepath.Join(h.state, "spore", "bad-worker", "fleet", "workers", "w.json"), "{")

				root = h.project("no-tasks-dir")
				h.must(os.RemoveAll(filepath.Join(root, "tasks")))
				h.write(filepath.Join(root, "tasks"), "a file, not a dir")
			},
			speech: []string{
				"Nothing needs you.",
				"I could not read all the state of bad history, bad limit, and 6 more.",
				"Nothing is running.",
			},
			check: func(t *testing.T, b Brief) {
				var got []string
				for _, u := range b.Unreadable {
					got = append(got, u.Project+":"+u.Reason)
				}
				sort.Strings(got)
				want := []string{
					"bad-history:" + ReasonHistory, "bad-limit:" + ReasonLimitState, "bad-role:" + ReasonRoleState,
					"bad-task:" + ReasonTaskFile, "bad-worker:" + ReasonWorkerState, "gone:" + ReasonMissing,
					"no-root:" + ReasonNoRoot, "no-tasks-dir:" + ReasonTasks,
				}
				if !slices.Equal(got, want) {
					t.Errorf("unreadable = %q", got)
				}
				if b.QuietProjects != 0 || b.LeftOut.Unreadable != 6 {
					t.Errorf("quiet = %d, left out = %+v", b.QuietProjects, b.LeftOut)
				}
			},
		},
		{
			name:   "session of a project with no state",
			setup:  func(h *host) { h.sessions = []string{"spore/stray/some-task"} },
			speech: []string{"Nothing needs you.", "I could not read all the state of stray.", "Running: some task in stray, with a worker."},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(t)
			c.setup(h)
			b := h.collect(h.options())
			if want := strings.Join(c.speech, "\n"); b.Speech != want {
				t.Errorf("speech:\n%s\nwant:\n%s", b.Speech, want)
			}
			if c.check != nil {
				c.check(t, b)
			}
		})
	}
}

func TestManyProjectsAreCapped(t *testing.T) {
	h := newHost(t)
	h.alert("login")
	h.alert("usage-limit")
	rc := task.VerdictRequestChanges
	for _, p := range []string{"alpha-web-app", "bravo-api-server", "charlie-data-jobs", "delta-mobile-client", "echo-docs-site", "foxtrot-build-tools"} {
		root := h.project(p)
		h.alert("coordinator-crash@" + p)
		h.event(p, events.Event{Kind: events.TaskDone, Slug: "replace-the-old-billing-export-job", TS: testNow.Add(-time.Hour)})
		h.taskFile(root, "rework-the-login-screen-layout", "active", task.LoopRole)
		h.rounds(root, "rework-the-login-screen-layout", 3, rc, rc, rc)
		h.taskFile(root, "move-nightly-report-to-queue", "active", task.LoopRole)
		h.rounds(root, "move-nightly-report-to-queue", 2, rc)
		h.sessions = append(h.sessions, "spore-role/"+p+"/move-nightly-report-to-queue/engineer")
		h.project(p + "-quiet")
	}
	b := h.collect(h.options())
	if n := len(strings.Fields(b.Speech)); n > maxWords {
		t.Errorf("%d words, want at most %d:\n%s", n, maxWords, b.Speech)
	}
	if len(b.NeedsYou) != 14 || len(b.Finished) != 6 || len(b.Running) != 6 || b.QuietProjects != 6 {
		t.Errorf("needs %d finished %d running %d quiet %d", len(b.NeedsYou), len(b.Finished), len(b.Running), b.QuietProjects)
	}
	for _, want := range []string{
		"Needs you. The login has expired. The usage limit is reached, with no reset time known.",
		" more.", "6 projects are quiet.",
	} {
		if !strings.Contains(b.Speech, want) {
			t.Errorf("speech lacks %q:\n%s", want, b.Speech)
		}
	}
	if b.LeftOut.NeedsYou < 11 || b.LeftOut.Finished < 4 || b.LeftOut.Running < 4 {
		t.Errorf("left out = %+v", b.LeftOut)
	}
}

func TestProjectFilter(t *testing.T) {
	h := newHost(t)
	h.alert("login@other")
	h.alert("coordinator-crash@other")
	root := h.project("web")
	h.project("other")
	h.taskFile(root, "add-export", "active", "")
	h.sessions = []string{"spore/web/add-export", "spore/other/thing"}
	o := h.options()
	o.Project = "web"
	b := h.collect(o)
	want := "Needs you. The login has expired.\nRunning: add export, with a worker."
	if b.Speech != want {
		t.Errorf("speech:\n%s\nwant:\n%s", b.Speech, want)
	}

	o.Project = "wbe"
	b = h.collect(o)
	want = "Needs you. The login has expired.\nI know of no project called wbe."
	if b.Speech != want {
		t.Errorf("speech:\n%s\nwant:\n%s", b.Speech, want)
	}
	if !slices.Equal(b.Unreadable, []Unreadable{{Project: "wbe", Reason: ReasonUnknownProject}}) || b.QuietProjects != 0 {
		t.Errorf("unknown project: %+v quiet %d", b.Unreadable, b.QuietProjects)
	}
}

func TestSpokenTaskNames(t *testing.T) {
	for _, c := range []struct{ slug, team, want string }{
		{"coordinator-inbox-past-the-wake-limit", "", "coordinator inbox past"},
		{"tidy-the", "", "tidy the"},
		{"hk-761-drop-stale-activation-error", "hk", "drop stale activation error"},
		{"mt3-9442-recipes-subcommand", "mt3", "recipes subcommand"},
		{"fix-vitec-hk-1254", "hk", "fix vitec"},
		{"fix-hk-761", "hk", "fix hk 761"},
		{"follow-up-to-hk-761", "hk", "follow up to hk"},
		{"hk-761-drop-stale-activation-error", "", "hk 761 drop stale"},
		{"drop-2023-audit-rows", "hk", "drop 2023 audit rows"},
		{"retry-on-http-429", "hk", "retry on http 429"},
		{"bump-node-to-22", "", "bump node to 22"},
	} {
		b := Brief{scoped: true, teams: map[string]string{"web": c.team}}
		if got := b.where(c.slug, "web"); got != c.want {
			t.Errorf("%s (team %q) = %q, want %q", c.slug, c.team, got, c.want)
		}
	}
}

func TestProjectFilterReportsDamagedLimitState(t *testing.T) {
	h := newHost(t)
	h.project("web")
	h.project("other")
	h.alert("usage-limit")
	h.write(filepath.Join(h.state, "spore", "coordinator", "other", "limit-resume.json"), "{")
	o := h.options()
	o.Project = "web"
	want := "Needs you. The usage limit is reached, with no reset time known.\n" +
		"I could not read all the state of other.\nNothing else is running.\n1 project is quiet."
	if b := h.collect(o); b.Speech != want {
		t.Errorf("speech:\n%s\nwant:\n%s", b.Speech, want)
	}
}

func TestTally(t *testing.T) {
	got := tally([]Finish{{Outcome: OutcomeDone}, {Outcome: OutcomeClosedUnmerged}, {Outcome: OutcomeReady}, {Outcome: OutcomeDone}})
	if want := "2 done, 1 ready for review, 1 closed with unmerged commits"; got != want {
		t.Errorf("tally = %q, want %q", got, want)
	}
}

func TestUnreadableAlertsAreNotQuiet(t *testing.T) {
	h := newHost(t)
	h.project("web")
	h.write(hooks.AlertsDir(), "a file, not a dir")
	b := h.collect(h.options())
	want := "I could not read the alerts, so a login or usage limit problem could be hiding."
	if b.AlertsKnown || !strings.HasPrefix(b.Speech, want) {
		t.Errorf("alerts known %v:\n%s", b.AlertsKnown, b.Speech)
	}
}

func TestJSONShape(t *testing.T) {
	h := newHost(t)
	keys := func(v any) []string {
		m := v.(map[string]any)
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	decode := func() map[string]any {
		raw, err := json.Marshal(h.collect(h.options()))
		h.must(err)
		var m map[string]any
		h.must(json.Unmarshal(raw, &m))
		return m
	}
	check := func(name string, got any, want ...string) {
		t.Helper()
		if !slices.Equal(keys(got), want) {
			t.Errorf("%s keys = %q, want %q", name, keys(got), want)
		}
	}
	top := []string{
		"alerts_known", "finished", "generated_at", "left_out", "needs_you", "quiet_projects",
		"running", "sessions_known", "since", "speech", "unreadable",
	}

	m := decode()
	check("empty", m, top...)
	for _, list := range []string{"needs_you", "finished", "running", "unreadable"} {
		if v, ok := m[list].([]any); !ok || len(v) != 0 {
			t.Errorf("%s = %#v, want []", list, m[list])
		}
	}

	root := h.project("web")
	h.alert("usage-limit")
	h.must(hooks.SaveLimitResume("web", hooks.LimitResume{ResetAt: testNow.Add(time.Hour), FireAt: testNow.Add(time.Hour)}))
	h.taskFile(root, "stuck", "active", task.LoopRole)
	h.rounds(root, "stuck", 3, task.VerdictRequestChanges, task.VerdictRequestChanges, task.VerdictRequestChanges)
	h.taskFile(root, "going", "active", task.LoopRole)
	h.rounds(root, "going", 1)
	h.event("web", events.Event{Kind: events.TaskDone, Slug: "shipped", TS: testNow.Add(-time.Hour)})
	h.event("lost", events.Event{Kind: events.TaskStart, Slug: "x"})
	h.sessions = []string{"spore-role/web/going/engineer"}

	m = decode()
	check("full", m, top...)
	at := func(list string, i int) any { return m[list].([]any)[i] }
	check("needs_you[limit]", at("needs_you", 0), "kind", "resets_at")
	check("needs_you[escalated]", at("needs_you", 1), "kind", "project", "task")
	check("finished", at("finished", 0), "at", "outcome", "project", "task")
	check("running", at("running", 0), "phase", "project", "reviewer", "reviewer_round", "task", "type")
	check("unreadable", at("unreadable", 0), "project", "reason")
	check("left_out", m["left_out"], "finished", "needs_you", "running", "unreadable")
}

func TestCollectWritesNothing(t *testing.T) {
	h := newHost(t)
	root := h.project("web")
	h.taskFile(root, "add-export", "active", "")
	h.taskFile(root, "dark-mode", "active", task.LoopRole)
	h.rounds(root, "dark-mode", 1)
	h.sessions = []string{"spore/web/add-export"}

	tree := func() []string {
		var out []string
		for _, dir := range []string{h.state, h.roots} {
			h.must(filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := d.Info()
				if err != nil {
					return err
				}
				out = append(out, path+" "+info.ModTime().String())
				return nil
			}))
		}
		return out
	}
	before := tree()
	h.collect(h.options())
	if after := tree(); !slices.Equal(before, after) {
		t.Errorf("state changed:\nbefore %q\nafter %q", before, after)
	}
}

func TestSpokenTime(t *testing.T) {
	at := func(day, hour, minute int) time.Time {
		return time.Date(2030, 3, day, hour, minute, 0, 0, testNow.Location())
	}
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		{at(5, 14, 15), "2:15 in the afternoon"},
		{at(5, 12, 0), "noon"},
		{at(5, 0, 0), "midnight"},
		{at(5, 0, 5), "12:05 at night"},
		{at(5, 9, 5), "9:05 in the morning"},
		{at(5, 19, 0), "7 in the evening"},
		{at(5, 23, 30), "11:30 at night"},
		{at(6, 0, 0), "midnight"},
		{at(7, 0, 0), "midnight on Thursday"},
		{at(6, 1, 0), "1 at night tomorrow"},
		{at(4, 23, 0), "11 at night yesterday"},
		{at(8, 8, 0), "8 in the morning on Friday"},
		{at(20, 8, 0), "8 in the morning on March 20"},
		{at(5, 12, 15).UTC(), "12:15 in the afternoon"},
	} {
		if got := spokenTime(c.t, testNow); got != c.want {
			t.Errorf("spokenTime(%s) = %q, want %q", c.t, got, c.want)
		}
	}
}
