package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/versality/spore/internal/task/frontmatter"
)

// RoleTaskRoot is the directory name at projectRoot that holds the
// per-task artifact tree for the role-based fleet. Layout under
// `<projectRoot>/.spore/<slug>/`:
//
//	spec.md                          one-shot cache of the canonical spec
//	responses/engineer-round-N.json  engineer's per-round handoff
//	reviews/A/round-N.json           reviewer A's per-round verdict
//	reviews/B/round-N.json           reviewer B's per-round verdict
//
// All three role panes (engineer + two reviewers) read and write the
// same tree, regardless of which worktree their cwd points at. The
// coordinator hands the absolute path to each pane via
// SPORE_TASK_DIR at spawn time.
const RoleTaskRoot = ".spore"

// LoopRole is the frontmatter `loop:` value that opts a task into the
// role-based loop. Carried in tasks/<slug>.md so the opt-in travels
// in the same write that flips `status: active`: the fleet reconciler
// sees both atomically and never homogeneous-spawns the slug, even
// before `.spore/<slug>/` exists on disk. The key is the only opt-in:
// `.spore/<slug>/` on its own never classifies a task as role-looped,
// since coordinators stage briefs there for generic tasks too.
const LoopRole = "role"

// RequireRoleLoop errors unless tasks/<slug>.md carries `loop: role`.
func RequireRoleLoop(tasksDir, slug string) error {
	loop, err := readLoopKey(tasksDir, slug)
	if err != nil {
		return err
	}
	if loop != LoopRole {
		return fmt.Errorf("task %s: not role-looped (frontmatter lacks loop: %s); add it to opt in", slug, LoopRole)
	}
	return nil
}

// RequireLoop returns the `loop:` value of tasks/<slug>.md and errors
// when the task has none.
func RequireLoop(tasksDir, slug string) (string, error) {
	loop, err := readLoopKey(tasksDir, slug)
	if err != nil {
		return "", err
	}
	if loop == "" {
		return "", fmt.Errorf("task %s: no loop (frontmatter lacks loop: <name>, e.g. loop: %s); add it to opt in", slug, LoopRole)
	}
	return loop, nil
}

func readLoopKey(tasksDir, slug string) (string, error) {
	path := filepath.Join(tasksDir, slug+".md")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	m, _, err := frontmatter.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("roletask: parse %s: %w", path, err)
	}
	return m.Loop, nil
}

// IsEscalated reports whether any `state/escalated-*` marker exists
// under `<roletaskdir>/state/`. The role-loop driver writes one such
// marker on a PhaseEscalated transition and removes them on the
// PhaseDone transition; callers (waybar chip, status) use the presence
// of any marker as the chip's "escalated" signal. A missing role-task
// dir returns (false, nil) so the chip stays quiet for slugs without
// an artifact tree yet.
func IsEscalated(projectRoot, slug string) (bool, error) {
	dir := filepath.Join(RoleTaskDir(projectRoot, slug), "state")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "escalated-") {
			return true, nil
		}
	}
	return false, nil
}

// IsReady reports whether the `state/ready` marker exists under
// `<roletaskdir>/state/`. The role-loop driver writes it on the
// PhaseDone transition; task.Done removes it when the operator
// finalises the task. A missing role-task or state dir returns
// (false, nil). Mirrors IsEscalated.
func IsReady(projectRoot, slug string) (bool, error) {
	marker := filepath.Join(RoleTaskDir(projectRoot, slug), "state", "ready")
	if _, err := os.Stat(marker); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ReviewerInstance is the per-spawn label for a reviewer pane. The
// coordinator sets SPORE_REVIEWER_INSTANCE at spawn so a single
// reviewer body serves both passes.
type ReviewerInstance string

const (
	ReviewerA ReviewerInstance = "A"
	ReviewerB ReviewerInstance = "B"
)

// Verdict values written into reviews/<instance>/round-N.json.
const (
	VerdictApprove        = "approve"
	VerdictRequestChanges = "request_changes"
)

// EngineerResponse is the engineer's structured handoff for one
// round. Persisted as `responses/engineer-round-N.json`. Author must
// be EngineerAuthor; see ParseEngineerResponse for the full schema.
type EngineerResponse struct {
	Author    string   `json:"author"`
	Addressed []string `json:"addressed"`
	Pushback  []string `json:"pushback"`
	Notes     string   `json:"notes,omitempty"`
	// Followups proposes out-of-scope work (new services, extra
	// features) for a separate PR instead of growing this one.
	Followups []string `json:"followups,omitempty"`
}

// Review is a reviewer's verdict for one round. Persisted as
// `reviews/<instance>/round-N.json`. Author must equal the instance
// directory the file sits in; see ParseReview.
type Review struct {
	Author   string   `json:"author"`
	Verdict  string   `json:"verdict"`
	Summary  string   `json:"summary"`
	Comments []string `json:"comments"`
}

// RoleTaskDir returns the absolute path to `<projectRoot>/.spore/<slug>/`.
func RoleTaskDir(projectRoot, slug string) string {
	return filepath.Join(projectRoot, RoleTaskRoot, slug)
}

// EnsureRoleTaskDir creates `<projectRoot>/.spore/<slug>/` plus the
// `responses/` and `reviews/{A,B}/` subdirectories. Idempotent.
func EnsureRoleTaskDir(projectRoot, slug string) (string, error) {
	if slug == "" {
		return "", errors.New("roletask: empty slug")
	}
	if err := EnsureRoleTaskRoot(projectRoot); err != nil {
		return "", err
	}
	root := RoleTaskDir(projectRoot, slug)
	for _, sub := range []string{
		"",
		"responses",
		filepath.Join("reviews", string(ReviewerA)),
		filepath.Join("reviews", string(ReviewerB)),
	} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			return "", err
		}
	}
	return root, nil
}

// EnsureRoleTaskRoot creates `<projectRoot>/.spore/` and git-excludes
// it, only when it creates it, so a drive tick that finds it does no
// git work. An exclude failure (read-only info/, another owner) is
// logged, never returned: it must not block a drive or a spawn.
func EnsureRoleTaskRoot(projectRoot string) error {
	dir := filepath.Join(projectRoot, RoleTaskRoot)
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := ExcludeRoleTaskRoot(projectRoot); err != nil {
		fmt.Fprintf(os.Stderr, "spore: git-exclude %s/ in %s: %v\n", RoleTaskRoot, projectRoot, err)
	}
	return nil
}

// ExcludeRoleTaskRoot adds `.spore/` to the repo's info/exclude so
// loop state never shows as untracked, which would trip a done check
// such as `git status --porcelain`. The consumer's tracked .gitignore
// is left alone. The exclude file lives in the common git dir, so a
// linked worktree updates the main repo's. Idempotent; a projectRoot
// that is not the top of its own repo (outside git, or a plain dir
// inside a parent repo) is a no-op.
func ExcludeRoleTaskRoot(projectRoot string) error {
	cmd := exec.Command("git", "-C", projectRoot, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	cmd.Env = withoutGitRepoEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	top, gitDir, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if !ok || !samePath(top, projectRoot) {
		return nil
	}
	path := filepath.Join(gitDir, "info", "exclude")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		switch strings.TrimSpace(line) {
		case RoleTaskRoot + "/", "/" + RoleTaskRoot + "/", RoleTaskRoot, "/" + RoleTaskRoot:
			return nil
		}
	}
	add := RoleTaskRoot + "/\n"
	if len(b) > 0 && b[len(b)-1] != '\n' {
		add = "\n" + add
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(add); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// withoutGitRepoEnv drops the variables that point git at a repo other
// than the one its -C dir is in.
func withoutGitRepoEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE":
			continue
		}
		out = append(out, kv)
	}
	return out
}

func samePath(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// WriteSpec caches body at `<roletaskdir>/spec.md`. The cache is
// immutable for the run; callers that want to revise the spec kill
// and restart the task. EnsureRoleTaskDir is called first so a
// fresh task tree springs into existence on the first write.
func WriteSpec(projectRoot, slug string, body []byte) error {
	root, err := EnsureRoleTaskDir(projectRoot, slug)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "spec.md"), body, 0o644)
}

// SpecExists reports whether `<roletaskdir>/spec.md` is already on
// disk. Callers driving the loop use this as the "cache is hot"
// signal: the cache is immutable for the run, so a present spec
// file short-circuits re-caching from the task file.
func SpecExists(projectRoot, slug string) bool {
	_, err := os.Stat(filepath.Join(RoleTaskDir(projectRoot, slug), "spec.md"))
	return err == nil
}

// CacheSpecFromTaskFile copies the body of `<tasksDir>/<slug>.md`
// (frontmatter stripped) into `<roletaskdir>/spec.md`. Idempotent:
// returns nil without touching the file when spec.md already exists,
// so callers can invoke it on every drive pass. Returns
// fs.ErrNotExist (wrapped) when the task file is missing.
func CacheSpecFromTaskFile(projectRoot, tasksDir, slug string) error {
	if SpecExists(projectRoot, slug) {
		return nil
	}
	taskPath := filepath.Join(tasksDir, slug+".md")
	raw, err := os.ReadFile(taskPath)
	if err != nil {
		return err
	}
	_, body, err := frontmatter.Parse(raw)
	if err != nil {
		return fmt.Errorf("roletask: parse %s: %w", taskPath, err)
	}
	return WriteSpec(projectRoot, slug, body)
}

// ReadSpec returns the cached spec body.
func ReadSpec(projectRoot, slug string) ([]byte, error) {
	return os.ReadFile(filepath.Join(RoleTaskDir(projectRoot, slug), "spec.md"))
}

// EngineerResponsePath returns the path of round N's engineer
// response file.
func EngineerResponsePath(projectRoot, slug string, round int) string {
	return filepath.Join(
		RoleTaskDir(projectRoot, slug),
		"responses",
		fmt.Sprintf("engineer-round-%d.json", round),
	)
}

// ReviewPath returns the path of the given reviewer's round-N
// verdict file.
func ReviewPath(projectRoot, slug string, instance ReviewerInstance, round int) string {
	return filepath.Join(
		RoleTaskDir(projectRoot, slug),
		"reviews",
		string(instance),
		fmt.Sprintf("round-%d.json", round),
	)
}

// WriteEngineerResponse persists r at round N. The parent dir is
// created on first write so engineers do not need a separate setup
// step. An empty Author is filled with EngineerAuthor.
func WriteEngineerResponse(projectRoot, slug string, round int, r EngineerResponse) error {
	if round < 1 {
		return fmt.Errorf("roletask: round must be >= 1, got %d", round)
	}
	if r.Author == "" {
		r.Author = EngineerAuthor
	}
	if r.Author != EngineerAuthor {
		return fmt.Errorf("roletask: engineer response author %q, want %q", r.Author, EngineerAuthor)
	}
	path := EngineerResponsePath(projectRoot, slug, round)
	return writeJSON(path, r)
}

// ReadEngineerResponse loads and validates round N. A missing file
// returns fs.ErrNotExist (wrapped); a malformed one an error wrapping
// ErrInvalidRoleFile.
func ReadEngineerResponse(projectRoot, slug string, round int) (EngineerResponse, error) {
	path := EngineerResponsePath(projectRoot, slug, round)
	b, err := os.ReadFile(path)
	if err != nil {
		return EngineerResponse{}, err
	}
	legacy, err := isLegacyFile(projectRoot, slug, relTo(RoleTaskDir(projectRoot, slug), path))
	if err != nil {
		return EngineerResponse{}, err
	}
	return ParseEngineerResponse(path, b, legacy)
}

// ListEngineerRounds returns the sorted round numbers present under
// `responses/`. Missing dir returns an empty slice.
func ListEngineerRounds(projectRoot, slug string) ([]int, error) {
	return listRounds(filepath.Join(RoleTaskDir(projectRoot, slug), "responses"), "engineer-round-")
}

// WriteReview persists v at round N under the given instance. An
// empty Author is filled with the instance; the result must pass
// ParseReview in strict mode.
func WriteReview(projectRoot, slug string, instance ReviewerInstance, round int, v Review) error {
	if round < 1 {
		return fmt.Errorf("roletask: round must be >= 1, got %d", round)
	}
	if err := validateInstance(instance); err != nil {
		return err
	}
	if v.Author == "" {
		v.Author = string(instance)
	}
	path := ReviewPath(projectRoot, slug, instance, round)
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := ParseReview(path, b, instance, false); err != nil {
		return fmt.Errorf("roletask: %w", err)
	}
	return writeJSON(path, v)
}

// ReadReview loads and validates round N from the given reviewer. A
// malformed file returns an error wrapping ErrInvalidRoleFile.
func ReadReview(projectRoot, slug string, instance ReviewerInstance, round int) (Review, error) {
	if err := validateInstance(instance); err != nil {
		return Review{}, err
	}
	path := ReviewPath(projectRoot, slug, instance, round)
	b, err := os.ReadFile(path)
	if err != nil {
		return Review{}, err
	}
	legacy, err := isLegacyFile(projectRoot, slug, relTo(RoleTaskDir(projectRoot, slug), path))
	if err != nil {
		return Review{}, err
	}
	return ParseReview(path, b, instance, legacy)
}

// ListReviewRounds returns the sorted round numbers under the given
// reviewer's directory.
func ListReviewRounds(projectRoot, slug string, instance ReviewerInstance) ([]int, error) {
	if err := validateInstance(instance); err != nil {
		return nil, err
	}
	dir := filepath.Join(RoleTaskDir(projectRoot, slug), "reviews", string(instance))
	return listRounds(dir, "round-")
}

func validateInstance(i ReviewerInstance) error {
	if i != ReviewerA && i != ReviewerB {
		return fmt.Errorf("roletask: reviewer instance %q must be %q or %q", i, ReviewerA, ReviewerB)
	}
	return nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}

// listRounds returns sorted round numbers parsed from filenames of
// the shape `<prefix><N>.json` in dir.
func listRounds(dir, prefix string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var rounds []int
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		num := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
		n, err := strconv.Atoi(num)
		if err != nil {
			continue
		}
		rounds = append(rounds, n)
	}
	sort.Ints(rounds)
	return rounds, nil
}

// doneRecordRoot holds the trees Done moved out of .spore/<slug>/. A
// slug never starts with ".", so it cannot collide with a task tree.
const doneRecordRoot = ".done"

const doneRecordStamp = "20060102T150405Z"

// archiveRoleTaskDir moves .spore/<slug>/ to
// .spore/.done/<slug>-<UTC stamp>/, so a later task reusing the slug
// starts its loop fresh while the finished task's spec, rounds and
// summary stay on disk as its record. A missing tree is not an error.
func archiveRoleTaskDir(projectRoot, slug string, now time.Time) error {
	src := RoleTaskDir(projectRoot, slug)
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return nil
	}
	root := filepath.Join(projectRoot, RoleTaskRoot, doneRecordRoot)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	base := filepath.Join(root, slug+"-"+now.UTC().Format(doneRecordStamp))
	dest := base
	for n := 2; ; n++ {
		if _, err := os.Lstat(dest); os.IsNotExist(err) {
			break
		}
		dest = fmt.Sprintf("%s-%d", base, n)
	}
	return os.Rename(src, dest)
}

// DoneRoleTaskDirs lists the records Done kept for slug, oldest first.
func DoneRoleTaskDirs(projectRoot, slug string) []string {
	entries, err := os.ReadDir(filepath.Join(projectRoot, RoleTaskRoot, doneRecordRoot))
	if err != nil {
		return nil
	}
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(slug) + `-\d{8}T\d{6}Z(-\d+)?$`)
	var out []string
	for _, e := range entries {
		if e.IsDir() && re.MatchString(e.Name()) {
			out = append(out, filepath.Join(projectRoot, RoleTaskRoot, doneRecordRoot, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}
