// Package fleet implements the worker-fleet reconciler: a short-
// lived pass that brings tmux sessions in line with the on-disk
// task queue. For each tasks/<slug>.md with status=active that has
// no live session, Reconcile spawns one (worktree + branch + tmux);
// for each session whose task no longer has status=active, it kills
// the session. Idempotent and exit-on-done; no daemon main loop.
//
// A user-level kill switch lives at the FlagPath
// (~/.local/state/spore/fleet-enabled, honouring XDG_STATE_HOME).
// Empty/missing means paused: Reconcile returns immediately without
// touching tmux. Present (any contents) means enabled.
package fleet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/versality/spore/internal/editor"
	"github.com/versality/spore/internal/matter"
	"github.com/versality/spore/internal/task"
	"github.com/versality/spore/internal/task/frontmatter"
)

// statusUnparseable marks a task file that exists but does not parse.
// It is never a frontmatter value: Parse rejects the file first.
const statusUnparseable = "?unparseable"

// DefaultMaxWorkers is the fallback concurrency cap when no override
// is set via flag, env, or spore.toml.
const DefaultMaxWorkers = 3

// Config drives a single reconcile pass.
type Config struct {
	TasksDir    string
	ProjectRoot string
	MaxWorkers  int
}

// Result is the outcome of one reconcile pass. Slug lists are
// sorted; sets are disjoint by construction (a slug appears in
// exactly one of Spawned / Kept / Skipped).
type Result struct {
	// Disabled is true when the kill-switch flag is missing and
	// Reconcile short-circuited. The slug lists are empty in that
	// case; the sessions already running (if any) are NOT reaped.
	Disabled bool

	// CoordinatorSpawned is true when this pass started the coordinator
	// session. The coordinator is never in the worker slug lists.
	CoordinatorSpawned bool

	Active  []string
	Spawned []string
	Reaped  []string
	Kept    []string
	Skipped []string
	// Failed lists the active tasks whose spawn failed this pass.
	Failed []string

	// BackedOff lists active tasks whose worker died on or soon after
	// its last spawn and is waiting out the respawn backoff.
	BackedOff []string

	// Warnings are non-fatal problems found in task frontmatter or loop
	// files, also logged to stderr.
	Warnings []string

	// InboxWatchdog is the lost-wakeup watchdog's outcome for this
	// pass. Zero-valued when the kill switch is off, since the
	// watchdog never runs then.
	InboxWatchdog InboxWatchdogResult

	// Matter is the per-matter sync outcome from the prelude pass.
	// Empty when no matters are configured. Errors do not abort
	// reconciliation: the worker pass still runs against whatever
	// tasks are on disk.
	Matter []MatterResult
}

// MatterResult records one matter's sync outcome for the pass.
type MatterResult struct {
	Name    string
	Created int
	Updated int
	Err     error
}

// Reconcile runs a single pass: list active tasks, list spore-prefix
// tmux sessions, reap stale sessions, then spawn missing ones up to
// the MaxWorkers cap. Honours the kill-switch flag at FlagPath. The
// singleton coordinator session is ensured alongside the worker fleet
// when the flag is on, and reaped when the flag goes off.
func Reconcile(cfg Config) (Result, error) {
	enabled, err := Enabled()
	if err != nil {
		return Result{}, err
	}
	if !enabled {
		// Worker sessions are kept alive on flag-disable so the
		// operator stays attached to in-flight work. The coordinator
		// is a kernel singleton with no operator-attached state worth
		// preserving, so we tear it down with the flag.
		ReapCoordinator(cfg.ProjectRoot)
		return Result{Disabled: true}, nil
	}

	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = DefaultMaxWorkers
	}

	// A coordinator that will not spawn is reported but does not end
	// the pass. Reaping and spawning workers is the reconciler's
	// primary job and none of it depends on the coordinator session;
	// returning here instead skipped matter sync, the inbox watchdog
	// and the whole worker pass, every 60s, for as long as the cause
	// persisted. The error is still returned to the caller at the end,
	// so nothing that acts on it today stops acting on it.
	var coordinatorErr error
	_, coordinatorSpawned, err := EnsureCoordinator(cfg.ProjectRoot)
	if err != nil {
		coordinatorErr = fmt.Errorf("coordinator: %w", err)
		fmt.Fprintln(os.Stderr, "fleet:", coordinatorErr)
	}

	matterRes := syncMatters(cfg.ProjectRoot)
	watchdogRes := reconcileInboxWatchdog(cfg)

	metas, err := task.List(cfg.TasksDir)
	if err != nil {
		return Result{}, err
	}
	unparseable, err := task.ListUnparseable(cfg.TasksDir)
	if err != nil {
		return Result{}, err
	}
	statusBySlug := map[string]string{}
	for _, u := range unparseable {
		statusBySlug[u.Slug] = statusUnparseable
		fmt.Fprintf(os.Stderr, "fleet: tasks/%s.md does not parse, keeping its session: %v\n", u.Slug, u.Err)
	}
	activeSet := map[string]bool{}
	sortOrderBySlug := map[string]float64{}
	for _, m := range metas {
		statusBySlug[m.Slug] = m.Status
		if m.Status == "active" {
			activeSet[m.Slug] = true
		}
		if v := m.Extra[matter.MatterSortOrderKey]; v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				sortOrderBySlug[m.Slug] = f
			}
		}
	}

	running, err := task.SpawnedSlugs(cfg.ProjectRoot)
	if err != nil {
		return Result{}, err
	}
	// The coordinator shares the spore-session prefix but is not a
	// worker; filter it out before the reap loop and the cap math so
	// EnsureCoordinator above stays the sole owner of its lifecycle.
	var workerSlugs []string
	runningSet := map[string]bool{}
	for _, s := range running {
		if s == CoordinatorSlug {
			continue
		}
		workerSlugs = append(workerSlugs, s)
		runningSet[s] = true
	}

	res := Result{CoordinatorSpawned: coordinatorSpawned, Matter: matterRes, InboxWatchdog: watchdogRes}

	// Reap first so freed slots count toward the cap on spawn.
	// Sessions for tasks the operator paused or blocked are kept
	// alive deliberately (the per-status semantics of pause/block).
	// So is a session whose task file exists but does not parse: one
	// bad edit must not kill a live worker. Sessions whose task is
	// done, missing, or in an unknown state are reaped.
	for _, slug := range workerSlugs {
		switch statusBySlug[slug] {
		case "active", "paused", "blocked", statusUnparseable:
			res.Kept = append(res.Kept, slug)
			continue
		}
		if err := task.Reap(cfg.TasksDir, cfg.ProjectRoot, slug); err != nil {
			return res, fmt.Errorf("reap %s: %w", slug, err)
		}
		res.Reaped = append(res.Reaped, slug)
		delete(runningSet, slug)
	}

	if _, err := reapFinishedLoopPanes(cfg.ProjectRoot, statusBySlug); err != nil {
		fmt.Fprintf(os.Stderr, "fleet: reap loop panes: %v\n", err)
	}

	// Stable iteration: sort by matter_sort_order ascending (lower
	// spawns first; tasks without a stamp sort after stamped ones), then
	// by slug. Stamps come from matter adapters such as linear's
	// kanban sortOrder, so an upstream reorder changes which active
	// task spawns next when MaxWorkers clips the active set.
	var actives []string
	for slug := range activeSet {
		actives = append(actives, slug)
	}
	sort.SliceStable(actives, func(i, j int) bool {
		ai, aiOK := sortOrderBySlug[actives[i]]
		aj, ajOK := sortOrderBySlug[actives[j]]
		switch {
		case aiOK && ajOK:
			if ai != aj {
				return ai < aj
			}
		case aiOK:
			return true
		case ajOK:
			return false
		}
		return actives[i] < actives[j]
	})
	res.Active = actives

	workersCfg, err := LoadWorkersConfig(cfg.ProjectRoot)
	if err != nil {
		return res, err
	}
	agentCounts := agentCountsFromMetas(metas, runningSet)

	// A task whose `loop:` key names a loop file (see LoadLoop; `role`
	// is the dev loop) is owned solely by DriveLoop. The homogeneous
	// spawn below must skip it: otherwise Reconcile would mint a
	// generic worker at spore/<project>/<slug> (invisible to
	// runningSet, which only tracks the spore-role/<project>/ prefix)
	// on top of the loop panes that edit the same wt/<slug> branch.
	// The key rides in the same file write that flips status to
	// active, so the watcher-triggered pass already sees it. The key is
	// the only opt-in: `.spore/<slug>/` presence is not, because
	// coordinators stage briefs there for generic tasks too. A name no
	// loop file carries keeps the generic worker; a loop file that does
	// not load starts nothing until it is fixed.
	looped := map[string]bool{}
	refused := map[string]bool{}
	for _, m := range metas {
		if m.Loop == "" || m.Status != "active" {
			continue
		}
		_, err := classifyLoop(cfg.ProjectRoot, m)
		var w string
		switch {
		case err == nil:
			looped[m.Slug] = true
			continue
		case errors.Is(err, ErrUnknownLoop):
			w = fmt.Sprintf("task %s: unknown loop: %q (no such loop file in bootstrap/loops/ or bundled); treating as a generic worker task", m.Slug, m.Loop)
		default:
			refused[m.Slug] = true
			w = fmt.Sprintf("task %s: loop %s: %v; not started", m.Slug, m.Loop, err)
		}
		fmt.Fprintln(os.Stderr, w)
		res.Warnings = append(res.Warnings, w)
	}

	// Only active workers count toward the cap. The coordinator pauses a
	// task right after its worker reports DONE; that session is kept for
	// the operator but is idle, and counting it starved the queue.
	activeRunning := 0
	for slug := range runningSet {
		if activeSet[slug] {
			activeRunning++
		}
	}

	// A failed spawn backs off and the pass moves on to the next task,
	// as does a failed agent assign (no backoff): returning early would
	// stop every looped task from being driven below. The first failure
	// is still returned to the caller.
	var spawnErr error
	now := time.Now()
	backoff := loadSpawnBackoff(cfg.ProjectRoot)
	// Looped and refused slugs are left out so prune drops any record
	// left from before the task opted into the loop.
	genericActive := map[string]bool{}
	for slug := range activeSet {
		if !looped[slug] && !refused[slug] {
			genericActive[slug] = true
		}
	}
	backoff.prune(runningSet, genericActive, now)
	defer func() {
		if err := backoff.save(); err != nil {
			fmt.Fprintln(os.Stderr, "fleet: spawn backoff:", err)
		}
	}()

	for _, slug := range actives {
		if looped[slug] || refused[slug] {
			continue
		}
		if runningSet[slug] {
			continue
		}
		if activeRunning >= cfg.MaxWorkers {
			res.Skipped = append(res.Skipped, slug)
			continue
		}
		if d := backoff.wait(slug, now); d > 0 {
			res.BackedOff = append(res.BackedOff, slug)
			fmt.Fprintf(os.Stderr, "fleet: %s died soon after its last spawn; next try in %s\n", slug, d.Round(time.Second))
			continue
		}
		picked, err := assignAgent(cfg.TasksDir, slug, workersCfg, agentCounts)
		if err != nil {
			res.Failed = append(res.Failed, slug)
			fmt.Fprintf(os.Stderr, "fleet: assign agent %s: %v\n", slug, err)
			if spawnErr == nil {
				spawnErr = fmt.Errorf("assign agent %s: %w", slug, err)
			}
			continue
		}
		if _, err := task.Ensure(cfg.TasksDir, slug); err != nil {
			backoff.failed(slug, now)
			res.Failed = append(res.Failed, slug)
			fmt.Fprintf(os.Stderr, "fleet: spawn %s: %v\n", slug, err)
			if spawnErr == nil {
				spawnErr = fmt.Errorf("ensure %s: %w", slug, err)
			}
			continue
		}
		backoff.spawned(slug, now)
		// Fire OnSpawn now that the session is up: this is the
		// rover-claim signal matter adapters bind their upstream
		// "in progress" mirror to (e.g. Linear's Ready -> In
		// Progress flip). Errors from a matter push do not roll
		// back the spawn; the worker is real, the kanban catches
		// up on the next reconcile pass.
		task.NotifyMatterSpawn(cfg.ProjectRoot, cfg.TasksDir, slug, os.Stderr)
		res.Spawned = append(res.Spawned, slug)
		runningSet[slug] = true
		activeRunning++
		agentCounts[picked]++
	}

	// Advance looped tasks. DriveLoop owns the worktree precondition
	// for these slugs (see the homogeneous-spawn skip above) and
	// creates `.spore/<slug>/` itself on the first tick, so a task
	// starts moving on the same pass that classified it.
	for _, slug := range actives {
		if !looped[slug] {
			continue
		}
		if _, err := DriveLoop(cfg.ProjectRoot, cfg.TasksDir, slug); err != nil && !errors.Is(err, ErrLoopBusy) {
			fmt.Fprintf(os.Stderr, "loop drive %s: %v\n", slug, err)
		}
	}

	if _, err := editor.RefreshWorkspace(cfg.ProjectRoot); err != nil {
		fmt.Fprintf(os.Stderr, "code workspace refresh: %v\n", err)
	}

	sort.Strings(res.Spawned)
	sort.Strings(res.Reaped)
	sort.Strings(res.Kept)
	sort.Strings(res.Skipped)
	sort.Strings(res.BackedOff)
	sort.Strings(res.Failed)
	return res, errors.Join(coordinatorErr, spawnErr)
}

// reconcileInboxWatchdog runs one lost-wakeup watchdog pass. A failure
// here is reported and swallowed: the watchdog is a recovery path, and
// a broken recovery path must not stop the reconciler from doing its
// primary job of keeping sessions in line with the queue.
func reconcileInboxWatchdog(cfg Config) InboxWatchdogResult {
	n, err := LoadInboxWatchdogEscalateAfter(cfg.ProjectRoot)
	if err != nil {
		fmt.Fprintln(os.Stderr, "inbox-watchdog: config:", err)
	}
	res, err := runInboxWatchdog(cfg, n, defaultInboxWatchdogDeps())
	if err != nil {
		fmt.Fprintln(os.Stderr, "inbox-watchdog:", err)
	}
	return res
}

// agentCountsFromMetas tallies the agent name carried in the
// frontmatter of every running worker, plus an empty-key bucket for
// running workers whose task has no `agent:` set yet (so the ratio
// balancer never overcounts a known agent based on a task spawned
// before this commit landed). The empty-key bucket is included in the
// totals selectByRatio sees so an unassigned legacy worker does not
// inflate its counterpart's deficit.
func agentCountsFromMetas(metas []frontmatter.Meta, running map[string]bool) map[string]int {
	out := map[string]int{}
	for _, m := range metas {
		if !running[m.Slug] {
			continue
		}
		out[m.Agent]++
	}
	return out
}

// assignAgent applies SelectAgent to the task at <tasksDir>/<slug>.md,
// then writes the chosen agent back into the file's frontmatter when
// it would change. Returns the agent name. A task whose `agent:` is
// already set short-circuits without touching the file.
func assignAgent(tasksDir, slug string, cfg WorkersConfig, counts map[string]int) (string, error) {
	path := filepath.Join(tasksDir, slug+".md")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	m, body, err := frontmatter.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", path, err)
	}
	picked := SelectAgent(m, cfg, counts)
	if m.Agent == picked {
		return picked, nil
	}
	m.Agent = picked
	if err := os.WriteFile(path, frontmatter.Write(m, body), 0o644); err != nil {
		return "", err
	}
	return picked, nil
}

// syncMatters runs Sync against every enabled matter under
// projectRoot, returning one MatterResult per attempted matter (in
// the order LoadFromProject returned them, i.e. sorted by name).
// Returns nil when no matters are configured. Errors are captured
// per-matter rather than bubbled so reconciliation continues even
// when one upstream is down.
func syncMatters(projectRoot string) []MatterResult {
	configs, err := matter.LoadFromProject(projectRoot)
	if err != nil {
		return []MatterResult{{Name: "", Err: fmt.Errorf("matter: load: %w", err)}}
	}
	if len(configs) == 0 {
		return nil
	}
	matters, err := matter.FromConfig(configs)
	if err != nil {
		return []MatterResult{{Name: "", Err: fmt.Errorf("matter: instantiate: %w", err)}}
	}
	if len(matters) == 0 {
		return nil
	}
	out := make([]MatterResult, 0, len(matters))
	ctx := context.Background()
	for _, m := range matters {
		c, u, err := m.Sync(ctx, projectRoot)
		out = append(out, MatterResult{Name: m.Name(), Created: c, Updated: u, Err: err})
	}
	return out
}

// LoadMaxWorkers reads `[fleet] max_workers = N` from a spore.toml
// at projectRoot, falling back to DefaultMaxWorkers when missing.
// Mirrors the tiny TOML subset accepted by `internal/align`.
func LoadMaxWorkers(projectRoot string) (int, error) {
	tomlPath := filepath.Join(projectRoot, "spore.toml")
	b, err := os.ReadFile(tomlPath)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultMaxWorkers, nil
		}
		return DefaultMaxWorkers, err
	}
	overrides, err := parseFleetTOML(string(b))
	if err != nil {
		return DefaultMaxWorkers, fmt.Errorf("fleet: parse %s: %w", tomlPath, err)
	}
	if v, ok := overrides["max_workers"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return DefaultMaxWorkers, fmt.Errorf("fleet: max_workers: want integer, got %q", v)
		}
		if n < 1 {
			return DefaultMaxWorkers, fmt.Errorf("fleet: max_workers must be >= 1, got %d", n)
		}
		return n, nil
	}
	return DefaultMaxWorkers, nil
}

// parseFleetTOML collects the scalar entries of the [fleet] section as
// raw strings (comments stripped, quotes kept for the caller to strip)
// so integer knobs (max_workers) and string knobs (account_tier) can
// share the section.
func parseFleetTOML(content string) (map[string]string, error) {
	out := map[string]string{}
	inFleet := false
	scanner := bufio.NewScanner(strings.NewReader(content))
	for lineNum := 1; scanner.Scan(); lineNum++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inFleet = strings.TrimSpace(line[1:len(line)-1]) == "fleet"
			continue
		}
		if !inFleet {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("line %d: malformed entry %q", lineNum, line)
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if i := strings.IndexByte(val, '#'); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		out[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// FlagPath returns the kill-switch path:
// `<XDG_STATE_HOME>/spore/fleet-enabled`, falling back to
// `$HOME/.local/state/spore/fleet-enabled` when XDG_STATE_HOME is
// unset. Reconcile short-circuits when this path is missing.
func FlagPath() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home := os.Getenv("HOME")
		if home == "" {
			return "", errors.New("fleet: HOME and XDG_STATE_HOME both unset")
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "spore", "fleet-enabled"), nil
}

// Enable creates the kill-switch flag (along with parent dirs).
// Idempotent.
func Enable() error {
	p, err := FlagPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

// Disable removes the kill-switch flag. Idempotent (missing flag is
// a no-op).
func Disable() error {
	p, err := FlagPath()
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Enabled reports whether the kill-switch flag is present.
func Enabled() (bool, error) {
	p, err := FlagPath()
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
