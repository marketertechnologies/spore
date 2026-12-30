package talk

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

var projectName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)

// Projects lists the coordinators known on the host: each project with
// an inbox under the coordinator state dir, sorted.
func Projects(coordinatorDir string) ([]string, error) {
	entries, err := os.ReadDir(coordinatorDir)
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("talk: %w", err)
	}
	out := []string{}
	for _, e := range entries {
		if !projectName.MatchString(e.Name()) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(coordinatorDir, e.Name(), "inbox")); err == nil && fi.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}
