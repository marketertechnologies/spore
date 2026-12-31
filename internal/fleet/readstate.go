package fleet

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/versality/spore/internal/task"
	"github.com/versality/spore/internal/task/frontmatter"
)

// Read-only views of reconciler state for reporting commands: nothing
// here creates a file or directory.

// ScanTasks is scanTasks for readers: the usable metas plus the names
// of the task files the reconciler would skip.
func ScanTasks(tasksDir string) (metas []frontmatter.Meta, bad []string, err error) {
	metas, badTasks, err := scanTasks(tasksDir)
	for _, b := range badTasks {
		bad = append(bad, b.File)
	}
	return metas, bad, err
}

// WorkerCrashLooped reports whether the reconciler stopped respawning
// slug's worker.
func WorkerCrashLooped(projectRoot, slug string) (bool, error) {
	base, err := task.StateDirForProject(projectRoot)
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(filepath.Join(base, "fleet", "workers", slug+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var g spawnGuard
	if err := json.Unmarshal(b, &g); err != nil {
		return false, err
	}
	return !g.mayRespawn(), nil
}

// CrashCappedRoles lists the roles of slug ("engineer",
// "reviewer-A") whose respawns stopped in the round snap is on.
func CrashCappedRoles(projectRoot, slug string, snap Snapshot) ([]string, error) {
	type role struct {
		key   string
		round int
	}
	var roles []role
	switch snap.Phase {
	case PhaseDone:
		return nil, nil
	case PhaseReviewA, PhaseReviewB:
		roles = []role{{"engineer", snap.EngineerRound}, {"reviewer-" + string(snap.CurrentReviewer), snap.ReviewerRound}}
	default:
		roles = []role{{"engineer", snap.EngineerRound}}
	}
	stateDir := filepath.Join(task.RoleTaskDir(projectRoot, slug), "state")
	var out []string
	for _, r := range roles {
		_, err := os.Stat(filepath.Join(stateDir, "respawn-capped-"+r.key+"-r"+strconv.Itoa(r.round)))
		switch {
		case err == nil:
			out = append(out, r.key)
		case !errors.Is(err, fs.ErrNotExist):
			return out, err
		}
	}
	return out, nil
}
