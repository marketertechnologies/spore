package fleet

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/versality/spore/internal/callbudget"
	"github.com/versality/spore/internal/ghapp"
	"github.com/versality/spore/internal/sandbox"
	"github.com/versality/spore/internal/task"
	"github.com/versality/spore/internal/task/frontmatter"
)

// RoleSpawnSpec describes a single role pane the coordinator wants
// alive for a task. The coordinator builds one per role / instance
// (engineer + reviewer A + reviewer B) and feeds them to SpawnRole.
type RoleSpawnSpec struct {
	// ProjectRoot is the main repo root. Required.
	ProjectRoot string
	// Slug is the task slug. Required.
	Slug string
	// Role is the role name ("engineer" or "reviewer"). Required.
	Role string
	// ReviewerInstance is the per-instance label. Required when Role
	// is "reviewer". Ignored otherwise.
	ReviewerInstance task.ReviewerInstance
	// RoleBodyPath is the absolute path to the role markdown that
	// the agent should consume as its first user message.
	// Defaults to ResolveRoleBody of <Role>.md, or of
	// reviewer-code-review.md for a reviewer slot in code-review mode.
	RoleBodyPath string
	// Cwd is the working directory for the pane. Defaults to the
	// task worktree at <ProjectRoot>/.worktrees/<Slug>/ for both
	// roles: the engineer commits there and the reviewer needs to
	// `git diff` the branch from there. A consumer with a non-
	// standard worktree layout must set Cwd explicitly.
	Cwd string
	// TasksDir holds <Slug>.md, read for the `agent:` frontmatter.
	// Defaults to <ProjectRoot>/tasks.
	TasksDir string
	// Agent is the command the pane execs. Empty resolves through the
	// reviewer slot's `agent`, then roleAgent.
	Agent string
}

// SessionName returns the tmux session name the spec spawns. For
// engineers: "spore-role/<project>/<slug>/engineer". For reviewers:
// "spore-role/<project>/<slug>/reviewer-<instance>". The "spore-role/"
// prefix keeps role panes off the existing fleet reconciler's spawn-
// and-reap path, which targets the "spore/" prefix.
func (s RoleSpawnSpec) SessionName() (string, error) {
	project, err := task.ProjectName(s.ProjectRoot)
	if err != nil {
		return "", err
	}
	switch s.Role {
	case "engineer":
		return fmt.Sprintf("spore-role/%s/%s/engineer", project, s.Slug), nil
	case "reviewer":
		if err := validateInstance(s.ReviewerInstance); err != nil {
			return "", err
		}
		return fmt.Sprintf("spore-role/%s/%s/reviewer-%s", project, s.Slug, s.ReviewerInstance), nil
	default:
		return "", fmt.Errorf("rolespawn: unknown role %q (want engineer or reviewer)", s.Role)
	}
}

// TmuxArgs returns the argv that `tmux <args>` would receive to spawn
// the session. Exposed so tests can assert on the env wiring without
// invoking tmux.
func (s RoleSpawnSpec) TmuxArgs() ([]string, error) {
	if s.ProjectRoot == "" {
		return nil, fmt.Errorf("rolespawn: empty project root")
	}
	if s.Slug == "" {
		return nil, fmt.Errorf("rolespawn: empty slug")
	}
	session, err := s.SessionName()
	if err != nil {
		return nil, err
	}

	slot, meta, agent, err := s.resolve()
	if err != nil {
		return nil, err
	}
	rolePath := s.RoleBodyPath
	if rolePath == "" {
		if rolePath, err = ResolveRoleBody(s.ProjectRoot, s.bodyName(slot)); err != nil {
			return nil, err
		}
	}
	cwd := s.Cwd
	if cwd == "" {
		cwd = filepath.Join(s.ProjectRoot, ".worktrees", s.Slug)
	}
	settings, err := s.settings(agent, meta)
	if err != nil {
		return nil, err
	}
	withBody, err := s.invocation(agent, meta, settings)
	if err != nil {
		return nil, err
	}

	taskDir := task.RoleTaskDir(s.ProjectRoot, s.Slug)
	project, err := task.ProjectName(s.ProjectRoot)
	if err != nil {
		return nil, err
	}

	args := []string{
		"new-session", "-d",
		"-s", session,
		"-c", cwd,
		"-e", "SPORE_TASK_SLUG=" + s.Slug,
		"-e", "SPORE_PROJECT_ROOT=" + s.ProjectRoot,
		"-e", "WT_PROJECT=" + project,
		"-e", "SPORE_TASK_DIR=" + taskDir,
		"-e", "SPORE_ROLE=" + s.Role,
	}
	if tier := task.LoadAccountTier(s.ProjectRoot); tier != "" {
		args = append(args, "-e", "SPORE_ACCOUNT_TIER="+tier)
	}
	if s.Role == "reviewer" {
		args = append(args, "-e", "SPORE_REVIEWER_INSTANCE="+string(s.ReviewerInstance))
		args = append(args, "-e", "SPORE_REVIEWER_MODE="+slot.Mode)
		prefix, err := s.reviewerPrefix(slot)
		if err != nil {
			return nil, err
		}
		args = append(args, "-e", "SPORE_REVIEWER_PREFIX="+prefix, "-e", "SPORE_REVIEWER_LABEL="+task.ReviewerLabel(prefix))
		if slot.Mode == ReviewerModeCodeReview {
			args = append(args, "-e", "SPORE_REVIEW_EFFORT="+slot.Effort)
		}
	}
	if s.Role == "engineer" {
		args = append(args, commitIdentityEnv(s.ProjectRoot)...)
	}
	args = append(args, task.SandboxSessionEnv(s.ProjectRoot, cwd, sandbox.WorkerPane)...)
	prelude := task.LoadPreStart(s.ProjectRoot).Prelude(s.ProjectRoot, s.Slug, roleKey(s))
	args = append(args, roleShellCommand(prelude, withBody, rolePath, roleBodyExecFailPath(filepath.Join(taskDir, "state"), roleKey(s))))
	return args, nil
}

// bodyName is the role body file the pane reads for its settled slot.
func (s RoleSpawnSpec) bodyName(slot ReviewerSlot) string {
	if slot.Mode == ReviewerModeCodeReview {
		return "reviewer-code-review.md"
	}
	return s.Role + ".md"
}

// BodySource says where the pane's role body comes from (see
// RoleBodySource), for status output.
func (s RoleSpawnSpec) BodySource() (string, error) {
	if s.RoleBodyPath != "" {
		return s.RoleBodyPath, nil
	}
	slot, _, _, err := s.resolve()
	if err != nil {
		return "", err
	}
	return RoleBodySource(s.ProjectRoot, s.bodyName(slot)), nil
}

// commitIdentityEnv authors engineer commits as the dispatching
// operator when the draft-PR flow is on: the app pushes, the operator
// is the commit author, so the operator can approve the app's PR. A
// github.toml that fails to load adds nothing; the mirror reports it.
func commitIdentityEnv(projectRoot string) []string {
	cfg, err := ghapp.LoadConfig(projectRoot)
	if err != nil || !cfg.Enabled() || cfg.CommitName == "" || cfg.CommitEmail == "" {
		return nil
	}
	var out []string
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		out = append(out, "-e", k+"_NAME="+cfg.CommitName, "-e", k+"_EMAIL="+cfg.CommitEmail)
	}
	return out
}

// resolve settles the pane's reviewer slot and agent in one place.
// Agent: the spec's Agent, else the slot's, else claude for an
// explicit code-review slot, else roleAgent. A defaulted code-review
// slot whose agent is non-claude drops to fleet; Effort is filled in
// code-review mode and cleared, with a warning, in fleet mode. Like
// the agent itself, the defaulted mode follows the config at each
// spawn, so editing the agent config mid-task can switch that slot's
// protocol between rounds (see docs/role-loop.md).
func (s RoleSpawnSpec) resolve() (slot ReviewerSlot, meta frontmatter.Meta, agent string, err error) {
	if s.Role == "reviewer" {
		cfg, err := LoadReviewersConfig(s.ProjectRoot)
		if err != nil {
			return slot, meta, "", err
		}
		slot = cfg.Slot(s.ReviewerInstance)
	}
	if s.Agent == "" {
		tasksDir := s.TasksDir
		if tasksDir == "" {
			tasksDir = filepath.Join(s.ProjectRoot, "tasks")
		}
		if meta, err = readRoleTaskMeta(tasksDir, s.Slug); err != nil {
			return slot, meta, "", err
		}
	}
	switch {
	case s.Agent != "":
		agent = s.Agent
	case slot.Agent != "":
		agent = slot.Agent
	case slot.Mode == ReviewerModeCodeReview && !slot.DefaultMode:
		agent = "claude"
	default:
		if agent, err = roleAgent(s.ProjectRoot, meta); err != nil {
			return slot, meta, "", err
		}
	}
	if s.Role != "reviewer" {
		return slot, meta, agent, nil
	}
	if slot.Mode == ReviewerModeCodeReview && slot.DefaultMode && !isClaudeAgent(agent) {
		slot.Mode = ReviewerModeFleet
	}
	switch {
	case slot.Mode == ReviewerModeCodeReview && slot.Effort == "":
		slot.Effort = DefaultReviewEffort
	case slot.Mode == ReviewerModeFleet && slot.Effort != "":
		warnRoleOnce("rolespawn: %s [fleet.reviewers.%s] effort %q ignored: slot runs in %s mode with agent %q\n", s.ProjectRoot, s.ReviewerInstance, slot.Effort, ReviewerModeFleet, agent)
		slot.Effort = ""
	}
	return slot, meta, agent, nil
}

// reviewerPrefix derives the pane's comment ID prefix from its own
// settled slot and the other slot as a spawn with no spec agent would
// settle it, so the same-mode case (S, D) is detected.
func (s RoleSpawnSpec) reviewerPrefix(slot ReviewerSlot) (string, error) {
	other := RoleSpawnSpec{ProjectRoot: s.ProjectRoot, Slug: s.Slug, Role: "reviewer", TasksDir: s.TasksDir, ReviewerInstance: task.ReviewerA}
	if s.ReviewerInstance == task.ReviewerA {
		other.ReviewerInstance = task.ReviewerB
	}
	otherSlot, _, _, err := other.resolve()
	if err != nil {
		return "", err
	}
	modes := map[task.ReviewerInstance]string{s.ReviewerInstance: slot.Mode, other.ReviewerInstance: otherSlot.Mode}
	return task.ReviewerPrefix(s.ReviewerInstance, modes[task.ReviewerA], modes[task.ReviewerB]), nil
}

// invocation returns the pane's agent command, ready for the role
// body as its last argument (see agentInvocations), for the agent
// resolve picked.
func (s RoleSpawnSpec) invocation(agent string, meta frontmatter.Meta, st task.AgentSettings) (string, error) {
	if s.Agent != "" || agent != "codex" {
		withBody, _, err := agentInvocations(agent, st)
		return withBody, err
	}
	cmd, err := task.CodexAgentCommand(meta, st)
	if err != nil {
		return "", err
	}
	return cmd + " --", nil
}

// settings returns the pane's model and effort: [agents.<role>]
// (reviewers overlaid by [agents.reviewer.<instance>]), then the task
// frontmatter when the pane runs the task's own agent.
func (s RoleSpawnSpec) settings(agent string, meta frontmatter.Meta) (task.AgentSettings, error) {
	cfg, err := task.LoadAgentsConfig(s.ProjectRoot)
	if err != nil {
		return task.AgentSettings{}, err
	}
	instance := ""
	if s.Role == "reviewer" {
		instance = string(s.ReviewerInstance)
	}
	withTask := false
	if s.Agent == "" {
		taskAgent, err := roleAgent(s.ProjectRoot, meta)
		if err != nil {
			return task.AgentSettings{}, err
		}
		withTask = sameAgent(agent, taskAgent)
	}
	return task.ResolveAgentSettings(cfg, s.Role, instance, meta, withTask), nil
}

func sameAgent(a, b string) bool {
	return a == b || isClaudeAgent(a) && isClaudeAgent(b)
}

// ResolvedAgent returns the agent the pane would run and the model and
// effort it would get, codex defaults filled in (see
// task.CodexEffective). For status output.
func (s RoleSpawnSpec) ResolvedAgent() (string, task.AgentSettings, error) {
	_, meta, agent, err := s.resolve()
	if err != nil {
		return "", task.AgentSettings{}, err
	}
	st, err := s.settings(agent, meta)
	if err != nil {
		return "", task.AgentSettings{}, err
	}
	if s.Agent == "" && agent == "codex" {
		st, err = task.CodexEffective(meta, st)
	}
	return agent, st, err
}

// roleAgent picks the agent for a task's role panes: the task's
// `agent:`, else the effective [fleet.workers] default (host overlay,
// then spore.toml), else claude. Ratio and rules are skipped on
// purpose: they depend on the running mix, and the engineer and
// reviewers of one task must not flip agents between ticks.
func roleAgent(projectRoot string, meta frontmatter.Meta) (string, error) {
	agent := meta.Agent
	if agent == "" {
		cfg, err := LoadWorkersConfig(projectRoot)
		if err != nil {
			return "", err
		}
		agent = cfg.Default
	}
	switch agent {
	case "", "claude-code":
		return "claude", nil
	}
	return agent, nil
}

func readRoleTaskMeta(tasksDir, slug string) (frontmatter.Meta, error) {
	path := filepath.Join(tasksDir, slug+".md")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return frontmatter.Meta{}, nil
	}
	if err != nil {
		return frontmatter.Meta{}, err
	}
	m, _, err := frontmatter.Parse(raw)
	if err != nil {
		return frontmatter.Meta{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return m, nil
}

// roleShellCommand execs the agent with the role body as its first
// prompt, behind the pre-start prelude when there is one; on hook
// failure the note heads the body. A body that is unreadable, empty or
// whitespace only at exec time fails the pane instead of starting a
// bare agent with no role: the exit counts as a death. With
// remain-on-exit off the pane's stderr is lost, so the reason is also
// written to failPath for ensureRolePane to quote in its notice.
func roleShellCommand(prelude, cmdWithBody, rolePath, failPath string) string {
	note := ""
	if prelude != "" {
		note = fmt.Sprintf("${%[1]s:+$%[1]s\n\n}", task.PreStartNoteVar)
	}
	q := shellSingleQuote(rolePath)
	msg := shellSingleQuote(fmt.Sprintf("role body %s is unreadable or empty; not starting the agent without its role", rolePath))
	record := ""
	if failPath != "" {
		record = fmt.Sprintf(`{ mkdir -p %s && printf '%%s\n' %s > %s; } 2>/dev/null; `,
			shellSingleQuote(filepath.Dir(failPath)), msg, shellSingleQuote(failPath))
	}
	return prelude + fmt.Sprintf(
		`if [ -r %[1]s ] && grep -q '[^[:space:]]' %[1]s 2>/dev/null; then exec %[2]s "%[3]s$(cat %[1]s)"; else %[4]secho "spore: "%[5]s >&2; exit 1; fi`,
		q, cmdWithBody, note, record, msg,
	)
}

// roleBodyExecFailPath is where a role pane's launch line records why
// it refused to start the agent.
func roleBodyExecFailPath(stateDir, key string) string {
	return filepath.Join(stateDir, "rolebody-exec-"+key)
}

// SpawnRole creates the tmux session for spec, idempotently. A live
// session at the computed name is left alone. Returns the session
// name plus whether a spawn actually happened.
func SpawnRole(spec RoleSpawnSpec) (string, bool, error) {
	name, err := spec.SessionName()
	if err != nil {
		return "", false, err
	}
	if hasSession(name) {
		return name, false, nil
	}
	args, err := spec.TmuxArgs()
	if err != nil {
		return "", false, err
	}
	if _, err := task.EnsureRoleTaskDir(spec.ProjectRoot, spec.Slug); err != nil {
		return "", false, err
	}
	out, err := callbudget.Command("tmux", args...).CombinedOutput()
	if err != nil {
		return "", false, fmt.Errorf("tmux new-session: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return name, true, nil
}

// ReapRole kills the tmux session for spec. Idempotent.
func ReapRole(spec RoleSpawnSpec) (bool, error) {
	name, err := spec.SessionName()
	if err != nil {
		return false, err
	}
	if !hasSession(name) {
		return false, nil
	}
	_ = callbudget.Command("tmux", "kill-session", "-t", name).Run()
	return true, nil
}

// EngineerSpec builds the engineer pane spec for a task.
func EngineerSpec(projectRoot, slug string) RoleSpawnSpec {
	return RoleSpawnSpec{ProjectRoot: projectRoot, Slug: slug, Role: "engineer"}
}

// ReviewerSpec builds a reviewer pane spec for the given instance.
func ReviewerSpec(projectRoot, slug string, instance task.ReviewerInstance) RoleSpawnSpec {
	return RoleSpawnSpec{
		ProjectRoot:      projectRoot,
		Slug:             slug,
		Role:             "reviewer",
		ReviewerInstance: instance,
	}
}

func validateInstance(i task.ReviewerInstance) error {
	if i != task.ReviewerA && i != task.ReviewerB {
		return fmt.Errorf("rolespawn: reviewer instance %q must be %q or %q", i, task.ReviewerA, task.ReviewerB)
	}
	return nil
}
