package spore

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// localStateLiteral is a string literal naming a path under .local/state.
var localStateLiteral = regexp.MustCompile(`"[^"\n]*\.local/state[^"\n]*"`)

// joinsLocalState reports a filepath.Join(..., ".local", "state", ...)
// or a ".local/state" path literal outside a comment.
func joinsLocalState(src string) bool {
	if strings.Contains(src, `".local", "state"`) {
		return true
	}
	for _, line := range strings.Split(src, "\n") {
		if t := strings.TrimSpace(line); !strings.HasPrefix(t, "//") && localStateLiteral.MatchString(t) {
			return true
		}
	}
	return false
}

// readsXDGStateHome reports a "XDG_STATE_HOME" literal outside a
// comment (an os.Getenv or os.LookupEnv of it), so a file cannot pass
// by only naming the variable in a comment.
func readsXDGStateHome(src string) bool {
	for _, line := range strings.Split(src, "\n") {
		if t := strings.TrimSpace(line); !strings.HasPrefix(t, "//") && strings.Contains(t, `"XDG_STATE_HOME"`) {
			return true
		}
	}
	return false
}

// Every spore state path falls back to ~/.local/state only when
// XDG_STATE_HOME is unset. A file that joins ".local", "state" without
// reading XDG_STATE_HOME builds a path a sandbox with a private
// XDG_STATE_HOME cannot redirect.
func TestStatePathsHonorXDGStateHome(t *testing.T) {
	notSpore := map[string]string{
		"internal/budget/usage.go":      "claude-accounts belongs to the account switcher, not spore",
		"internal/hooks/watchinbox.go":  "WT_STATE (wt's layout) overrides it; wt does not read XDG_STATE_HOME",
		"internal/sandbox/sandbox.go":   "the floor is rendered once into the host-wide managed drop-in, where no pane's XDG_STATE_HOME is known (see DefaultAllowWrite)",
		"internal/infect/infect.go":     "provisions a fresh host's spore user, which has no XDG_STATE_HOME",
		"internal/hooks/permissions.go": "deny rules rendered once into the host-wide managed drop-in, like the sandbox floor",
		"internal/sandbox/policy.go":    "allow_write refusal patterns that mirror the floor's default-state-dir paths",
		"cmd/spore/align_cmd.go":        "help text only; the path itself comes from align.Paths",
	}
	var bad []string
	for _, root := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s := string(b)
			if joinsLocalState(s) && !readsXDGStateHome(s) && notSpore[filepath.ToSlash(p)] == "" {
				bad = append(bad, p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(bad) > 0 {
		t.Errorf("state paths ignore XDG_STATE_HOME (use events.BaseDir or task.CoordinatorStateDir): %v", bad)
	}
}
