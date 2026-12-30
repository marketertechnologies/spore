// Package brief answers "what is going on?" across every project on
// the host, as facts and as a few sentences to be read aloud. It only
// reads: spore's state files, the task trees and the tmux session
// list. See docs/presence-brief.md.
package brief

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/fleet"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/matter"
	"github.com/versality/spore/internal/task"
	"github.com/versality/spore/internal/task/frontmatter"
)

// Kinds of Need, in the order they are listed.
const (
	KindLogin      = "login"
	KindUsageLimit = "usage_limit"
	KindEscalated  = "escalated"
	KindCrashLoop  = "crash_loop"
)

// Outcomes of a Finish.
const (
	OutcomeDone  = "done"
	OutcomeReady = "ready_for_review"
	// OutcomeClosedUnmerged is a forced done over commits the base does
	// not reach: abandoned, or squash-merged. The ledger cannot tell.
	OutcomeClosedUnmerged = "closed_unmerged"
)

// Types of a Run.
const (
	TypeWorker   = "worker"
	TypeRoleLoop = "role_loop"
)

// Reasons a project is Unreadable.
const (
	ReasonNoRoot      = "no_project_root"
	ReasonMissing     = "project_missing"
	ReasonHistory     = "history_unreadable"
	ReasonTasks       = "tasks_unreadable"
	ReasonTaskFile    = "task_file_corrupt"
	ReasonRoleState   = "role_state_corrupt"
	ReasonLimitState  = "limit_state_corrupt"
	ReasonWorkerState = "worker_state_corrupt"
	// ReasonUnknownProject marks an Options.Project nothing on the host
	// knows.
	ReasonUnknownProject = "unknown_project"
)

// RoleWorker and RoleCoordinator are the Need roles that are not role
// panes; those are "engineer" and "reviewer-<instance>".
const (
	RoleWorker      = "worker"
	RoleCoordinator = "coordinator"
)

// Brief is the answer. The JSON names are stable: docs/presence-brief.md
// lists them for other features to use.
type Brief struct {
	GeneratedAt   time.Time    `json:"generated_at"`
	Since         time.Time    `json:"since"`
	Speech        string       `json:"speech"`
	SessionsKnown bool         `json:"sessions_known"`
	AlertsKnown   bool         `json:"alerts_known"`
	NeedsYou      []Need       `json:"needs_you"`
	Finished      []Finish     `json:"finished"`
	Running       []Run        `json:"running"`
	QuietProjects int          `json:"quiet_projects"`
	Unreadable    []Unreadable `json:"unreadable"`
	LeftOut       LeftOut      `json:"left_out"`

	// scoped is set for a one-project brief, whose sentences leave the
	// project name out.
	scoped   bool
	projects int
	// unknown is the Options.Project that names no project.
	unknown string
	// spoken holds the name read out for each project, teams its
	// tracker's team key.
	spoken map[string]string
	teams  map[string]string
}

// Need is one thing only the operator can clear. Login and usage limit
// are host-wide and carry no project.
type Need struct {
	Kind         string     `json:"kind"`
	Project      string     `json:"project,omitempty"`
	Task         string     `json:"task,omitempty"`
	Role         string     `json:"role,omitempty"`
	ResetsAt     *time.Time `json:"resets_at,omitempty"`
	ResumeGaveUp bool       `json:"resume_gave_up,omitempty"`
}

// Finish is a task that finished inside the window.
type Finish struct {
	Project string    `json:"project"`
	Task    string    `json:"task"`
	Outcome string    `json:"outcome"`
	At      time.Time `json:"at"`
}

// Run is a task with a live session. ReviewerRound is the round being
// reviewed, or the one being revised against.
type Run struct {
	Project       string `json:"project"`
	Task          string `json:"task"`
	Type          string `json:"type"`
	Phase         string `json:"phase,omitempty"`
	Reviewer      string `json:"reviewer,omitempty"`
	ReviewerRound int    `json:"reviewer_round,omitempty"`
	// HeldOnCheck is set in a review phase whose reviewer waits for
	// the engineer check.
	HeldOnCheck bool `json:"held_on_check,omitempty"`
}

// Unreadable is a project whose state is missing or damaged, so what
// the brief says about it may be incomplete.
type Unreadable struct {
	Project string `json:"project"`
	Reason  string `json:"reason"`
}

// LeftOut counts the entries each section of Speech did not name.
type LeftOut struct {
	NeedsYou   int `json:"needs_you"`
	Finished   int `json:"finished"`
	Running    int `json:"running"`
	Unreadable int `json:"unreadable"`
}

// Options drives Collect.
type Options struct {
	Now    time.Time
	Window time.Duration
	// Project limits the brief to one project; login and usage limit
	// stay, since they are host-wide.
	Project string
	// Sessions lists the tmux session names.
	Sessions func() ([]string, error)
	// InTmux says the caller runs under tmux, so a server with no
	// session at all means it is out of reach, not idle.
	InTmux bool
}

// Collect reads the host's state and renders the sentences. It fails
// only when the spore state dir itself cannot be read; a single
// damaged project is listed in Unreadable.
func Collect(o Options) (Brief, error) {
	b := Brief{
		GeneratedAt: o.Now.Truncate(time.Second),
		Since:       o.Now.Add(-o.Window).Truncate(time.Second),
		NeedsYou:    []Need{},
		Finished:    []Finish{},
		Running:     []Run{},
		Unreadable:  []Unreadable{},
		scoped:      o.Project != "",
		teams:       map[string]string{},
	}

	sessions, err := o.Sessions()
	b.SessionsKnown = err == nil && (len(sessions) > 0 || !o.InTmux)
	if !b.SessionsKnown {
		sessions = nil
	}
	claims, err := hooks.Claims()
	b.AlertsKnown = err == nil

	names, err := discover(sessions, claims)
	if err != nil {
		return Brief{}, err
	}
	limits := readLimits(names)
	b.spoken = spokenNames(names)
	all := names

	switch {
	case o.Project == "":
	case slices.Contains(names, o.Project):
		names = []string{o.Project}
	default:
		names, b.unknown = nil, o.Project
		b.Unreadable = append(b.Unreadable, Unreadable{Project: o.Project, Reason: ReasonUnknownProject})
	}
	b.projects = len(names)
	for _, name := range names {
		c := collector{b: &b, name: name, sessions: sessions, claims: claims}
		if limits.bad[name] {
			c.unreadable(ReasonLimitState)
		}
		c.collect()
	}
	// The usage limit is the host's: damaged resume state counts
	// whichever project was asked about.
	for _, name := range all {
		if limits.bad[name] && !slices.Contains(names, name) {
			b.Unreadable = append(b.Unreadable, Unreadable{Project: name, Reason: ReasonLimitState})
		}
	}
	hostNeeds(&b, claims, limits, o.Now)

	rank := map[string]int{KindLogin: 0, KindUsageLimit: 1, KindEscalated: 2, KindCrashLoop: 3}
	sort.SliceStable(b.NeedsYou, func(i, j int) bool { return rank[b.NeedsYou[i].Kind] < rank[b.NeedsYou[j].Kind] })
	sort.SliceStable(b.Finished, func(i, j int) bool { return b.Finished[i].At.After(b.Finished[j].At) })
	render(&b)
	return b, nil
}

// discover names every project with state, a live agent session or an
// alert of its own, sorted.
func discover(sessions []string, claims []hooks.Claim) ([]string, error) {
	base, err := events.BaseDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(base)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		for _, f := range []string{events.FileName, events.FileName + ".1", events.RootFile} {
			// An error other than "not there" still names a project:
			// it is then reported as unreadable.
			if _, err := os.Stat(filepath.Join(base, e.Name(), f)); !errors.Is(err, fs.ErrNotExist) {
				seen[e.Name()] = true
			}
		}
	}
	for _, s := range sessions {
		if p, _, ok := fleet.ManagedSession(s, ""); ok {
			seen[p] = true
		}
	}
	for _, c := range claims {
		if c.Project != "" {
			seen[c.Project] = true
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

type limitStates struct {
	states []hooks.LimitResume
	bad    map[string]bool
}

// readLimits reads every project's resume state: the usage limit is
// the account's, so any project may hold its reset time.
func readLimits(names []string) limitStates {
	l := limitStates{bad: map[string]bool{}}
	for _, n := range names {
		s, ok, err := hooks.ReadLimitResume(n)
		switch {
		case err != nil:
			l.bad[n] = true
		case ok:
			l.states = append(l.states, s)
		}
	}
	return l
}

func hostNeeds(b *Brief, claims []hooks.Claim, limits limitStates, now time.Time) {
	claimed := map[hooks.AlertKind]bool{}
	for _, c := range claims {
		claimed[c.Kind] = true
	}
	if claimed[hooks.AlertLogin] {
		b.NeedsYou = append(b.NeedsYou, Need{Kind: KindLogin})
	}

	var ahead, held time.Time
	gaveUp := false
	for _, s := range limits.states {
		if s.GiveUpHeld(now) {
			gaveUp = true
		}
		if s.Pending() && s.ResetAt.After(now) && s.ResetAt.After(ahead) {
			ahead = s.ResetAt
		}
		if (s.Pending() || s.GiveUpHeld(now)) && s.ResetAt.After(held) {
			held = s.ResetAt
		}
	}
	if !claimed[hooks.AlertUsageLimit] && ahead.IsZero() {
		return
	}
	need := Need{Kind: KindUsageLimit, ResumeGaveUp: gaveUp}
	reset := ahead
	if reset.IsZero() {
		reset = held
	}
	if !reset.IsZero() {
		need.ResetsAt = &reset
	}
	b.NeedsYou = append(b.NeedsYou, need)
}

// collector gathers one project into the brief.
type collector struct {
	b        *Brief
	name     string
	sessions []string
	claims   []hooks.Claim

	reasons []string
	// damaged holds the slugs whose task file does not parse.
	damaged map[string]bool
}

func (c *collector) unreadable(reason string) {
	if slices.Contains(c.reasons, reason) {
		return
	}
	c.reasons = append(c.reasons, reason)
	c.b.Unreadable = append(c.b.Unreadable, Unreadable{Project: c.name, Reason: reason})
}

// taskState is what the brief needs to know about an active task.
type taskState struct {
	meta    frontmatter.Meta
	snap    fleet.Snapshot
	derived bool
	// waiting is set when the task is already listed under needs-you.
	waiting bool
}

func (c *collector) collect() {
	needs, finished, running := len(c.b.NeedsYou), len(c.b.Finished), len(c.b.Running)

	for _, cl := range c.claims {
		if cl.Kind == hooks.AlertCoordinatorCrash && cl.Project == c.name {
			c.b.NeedsYou = append(c.b.NeedsYou, Need{Kind: KindCrashLoop, Project: c.name, Role: RoleCoordinator})
		}
	}
	c.history()

	root := events.ProjectRoot(c.name)
	var tasks map[string]*taskState
	switch {
	case root == "":
		c.unreadable(ReasonNoRoot)
	case !isDir(root):
		c.unreadable(ReasonMissing)
	default:
		c.b.teams[c.name] = trackerTeam(root)
		tasks = c.tasks(root)
	}
	c.running(tasks)

	quiet := len(c.reasons) == 0 && needs == len(c.b.NeedsYou) && finished == len(c.b.Finished) && running == len(c.b.Running)
	// Without the session list an active task may well be running.
	if quiet && (c.b.SessionsKnown || len(tasks) == 0) {
		c.b.QuietProjects++
	}
}

// trackerTeam is the team key of the project's Linear tracker, lower
// case, or "" when it declares none.
func trackerTeam(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "spore.toml"))
	if err != nil {
		return ""
	}
	configs, err := matter.LoadFromString(string(raw))
	if err != nil {
		return ""
	}
	for _, cfg := range configs {
		if cfg.Name == "linear" {
			return strings.ToLower(cfg.Option("team", ""))
		}
	}
	return ""
}

// history reads the ledger for what finished inside the window.
func (c *collector) history() {
	evs, skipped, err := events.ReadCounted(c.name, c.b.Since)
	if err != nil || skipped > 0 {
		c.unreadable(ReasonHistory)
	}
	last := map[string]Finish{}
	for _, e := range evs {
		if e.Slug == "" {
			continue
		}
		f := Finish{Project: c.name, Task: e.Slug, At: e.TS}
		switch {
		case e.Kind == events.TaskDone:
			f.Outcome = OutcomeDone
			if e.Fields["unmerged_discarded"] != "" {
				f.Outcome = OutcomeClosedUnmerged
			}
			last[e.Slug] = f
		case e.Kind == events.RolePhase && e.Detail == string(fleet.PhaseDone):
			if o := last[e.Slug].Outcome; o != OutcomeDone && o != OutcomeClosedUnmerged {
				f.Outcome = OutcomeReady
				last[e.Slug] = f
			}
		case e.Kind == events.TaskStart, e.Kind == events.RolePhase:
			// Started again or reopened since.
			delete(last, e.Slug)
		}
	}
	slugs := make([]string, 0, len(last))
	for s := range last {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	for _, s := range slugs {
		c.b.Finished = append(c.b.Finished, last[s])
	}
}

// tasks reads the active tasks and lists the escalated and
// crash-looped ones under needs-you.
func (c *collector) tasks(root string) map[string]*taskState {
	metas, bad, err := fleet.ScanTasks(filepath.Join(root, "tasks"))
	if err != nil {
		c.unreadable(ReasonTasks)
		return nil
	}
	c.damaged = map[string]bool{}
	for _, f := range bad {
		if !strings.EqualFold(f, "README.md") {
			c.unreadable(ReasonTaskFile)
			c.damaged[strings.TrimSuffix(f, ".md")] = true
		}
	}
	out := map[string]*taskState{}
	for _, m := range metas {
		if m.Status != "active" {
			continue
		}
		t := &taskState{meta: m}
		out[m.Slug] = t
		if m.Loop == task.LoopRole {
			c.roleTask(root, t)
			continue
		}
		looped, err := fleet.WorkerCrashLooped(root, m.Slug)
		if err != nil {
			c.unreadable(ReasonWorkerState)
		}
		// A live session is a restart by hand the record has not caught
		// up with.
		if looped && !slices.Contains(c.sessions, "spore/"+c.name+"/"+m.Slug) && !slices.Contains(c.sessions, m.Session) {
			c.need(t, KindCrashLoop, RoleWorker)
		}
	}
	return out
}

func (c *collector) need(t *taskState, kind, role string) {
	t.waiting = true
	c.b.NeedsYou = append(c.b.NeedsYou, Need{Kind: kind, Project: c.name, Task: t.meta.Slug, Role: role})
}

func (c *collector) roleTask(root string, t *taskState) {
	slug := t.meta.Slug
	if !validRoleFiles(root, slug) {
		c.unreadable(ReasonRoleState)
	}
	snap, err := fleet.DeriveSnapshot(root, slug)
	if err != nil {
		c.unreadable(ReasonRoleState)
		return
	}
	t.snap, t.derived = snap, true
	if snap.Phase == fleet.PhaseEscalated {
		c.need(t, KindEscalated, "")
	}
	capped, err := fleet.CrashCappedRoles(root, slug, snap)
	if err != nil {
		c.unreadable(ReasonRoleState)
	}
	for _, role := range capped {
		if !slices.Contains(c.sessions, "spore-role/"+c.name+"/"+slug+"/"+role) {
			c.need(t, KindCrashLoop, role)
		}
	}
}

func validRoleFiles(root, slug string) bool {
	files, err := task.ListRoleFiles(root, slug)
	if err != nil {
		return false
	}
	for _, f := range files {
		if task.ValidateRoleFile(root, slug, f) != nil {
			return false
		}
	}
	return true
}

// running lists the tasks with a live session. A session whose task
// cannot be read (tasks is nil, or its file is damaged) is listed bare.
func (c *collector) running(tasks map[string]*taskState) {
	live := map[string]string{}
	for _, s := range c.sessions {
		p, slug, ok := fleet.ManagedSession(s, c.name)
		switch {
		case !ok || p != c.name || slug == fleet.CoordinatorSlug:
		case strings.HasPrefix(s, "spore-role/"):
			live[slug] = TypeRoleLoop
		case live[slug] == "":
			live[slug] = TypeWorker
		}
	}
	for slug, t := range tasks {
		if t.meta.Session != "" && slices.Contains(c.sessions, t.meta.Session) && live[slug] == "" {
			live[slug] = TypeWorker
		}
	}
	slugs := make([]string, 0, len(live))
	for s := range live {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		r := Run{Project: c.name, Task: slug, Type: live[slug]}
		if tasks != nil && !c.damaged[slug] {
			t := tasks[slug]
			// Paused and blocked tasks keep their sessions; they are
			// not running.
			if t == nil || t.waiting || (t.derived && t.snap.Phase == fleet.PhaseDone) {
				continue
			}
			if t.derived {
				r.Type = TypeRoleLoop
				r.Phase = string(t.snap.Phase)
				r.Reviewer = string(t.snap.CurrentReviewer)
				r.ReviewerRound = t.snap.ReviewerRound
				r.HeldOnCheck = t.snap.Check == task.CheckPending
				if t.snap.Phase == fleet.PhaseReviewA || t.snap.Phase == fleet.PhaseReviewB {
					r.ReviewerRound++
				}
			}
		}
		c.b.Running = append(c.b.Running, r)
	}
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
