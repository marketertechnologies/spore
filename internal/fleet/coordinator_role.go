package fleet

import (
	"errors"
	"fmt"
	"path/filepath"

	spore "github.com/versality/spore"
)

// coordinatorRoleFallback says how a claude or codex launch takes
// rolePath. bundled is the materialized BundledCoordinatorRole, set
// when rolePath is the project's own role file and that is usable or
// absent: the pane command falls back to it if the file is gone by the
// time it runs. notice is what the operator should hear: no role file,
// or one that is broken, or configured and missing, which is never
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
	case !own && found == "":
		return "", fmt.Sprintf("spore: coordinator role %s is missing; starting without it\n", path)
	case !own:
		return "", ""
	}
	bundled, err = materializeRole(projectRoot, "coordinator.md", spore.BundledCoordinatorRole)
	switch {
	case found != "":
		return bundled, ""
	case err != nil:
		return "", fmt.Sprintf("spore: no %s and the bundled coordinator role cannot be written (%v); starting without it\n", path, err)
	}
	return bundled, bundledRoleNotice(path)
}

func bundledRoleNotice(path string) string {
	return fmt.Sprintf("spore: no %s; using the bundled coordinator role\n", path)
}

// roleAbsentTest is the shell test for "there is no role file at
// rolePath". As in projectFile, a dangling symlink or a directory that
// cannot be searched on the way to it is broken, not absent.
func roleAbsentTest(rolePath string) string {
	file := shellSingleQuote(rolePath)
	test := fmt.Sprintf("[ ! -e %[1]s ] && [ ! -L %[1]s ]", file)
	dir := filepath.Dir(rolePath)
	for _, d := range []string{dir, filepath.Dir(dir)} {
		test += fmt.Sprintf(" && ! { [ -L %[1]s ] && [ ! -e %[1]s ]; } && ! { [ -d %[1]s ] && [ ! -x %[1]s ]; }", shellSingleQuote(d))
	}
	return test
}
