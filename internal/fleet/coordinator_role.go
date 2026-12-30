package fleet

import (
	"errors"
	"fmt"
	"path/filepath"

	spore "github.com/versality/spore"
)

// coordinatorRoleFallback says how a claude or codex launch takes
// rolePath. bundled is the materialized BundledCoordinatorRole, set
// only when rolePath is the project's own role file and there is none.
// notice is what the operator should hear: that fallback, or a role
// file that is broken, or configured and missing, which is never
// replaced. A launcher agent does the same itself
// (spore-coordinator-launch).
func coordinatorRoleFallback(projectRoot, rolePath string) (bundled, notice string) {
	path := rolePath
	if !filepath.IsAbs(path) {
		path = filepath.Join(projectRoot, path)
	}
	own := filepath.Clean(path) == filepath.Join(projectRoot, "bootstrap", "coordinator", "role.md")
	var found string
	var err error
	if own {
		found, err = projectFile(projectRoot, "bootstrap", "coordinator", "role.md")
	} else {
		found, err = projectFile(filepath.Dir(path), filepath.Base(path))
	}
	var broken *RoleBodyError
	switch {
	case errors.As(err, &broken):
		return "", fmt.Sprintf("spore: coordinator role %s %s; starting without it\n", broken.Path, broken.Reason)
	case found != "":
		return "", ""
	case !own:
		return "", fmt.Sprintf("spore: coordinator role %s is missing; starting without it\n", path)
	}
	bundled, err = materializeRole(projectRoot, "coordinator.md", spore.BundledCoordinatorRole)
	if err != nil {
		return "", fmt.Sprintf("spore: no %s and the bundled coordinator role cannot be written (%v); starting without it\n", path, err)
	}
	return bundled, fmt.Sprintf("spore: no %s; using the bundled coordinator role\n", path)
}
