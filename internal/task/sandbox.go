package task

import (
	"fmt"
	"os"

	"github.com/versality/spore/internal/sandbox"
)

// SandboxSessionEnv returns the tmux `-e` arguments that turn the
// Claude Code sandbox on for a pane of projectRoot running in dir, and
// prepares dir's checkout for it. kind picks the masking (a worker or
// role pane cannot reach the tmux socket). The extras come from the host
// policy. Problems are warnings: a spawn never fails over them, and a
// policy that cannot be fetched keeps the sandbox on without extras.
func SandboxSessionEnv(projectRoot, dir string, kind sandbox.PaneKind) []string {
	if kind == sandbox.WorkerPane {
		for _, p := range sandbox.EnsureTmuxDirs() {
			fmt.Fprintf(os.Stderr, "spore: sandbox: %s\n", p)
		}
	}
	env, err := sandbox.PaneEnv(projectRoot, kind)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore: %s: %v\n", projectRoot, err)
	}
	if len(env) == 0 {
		return nil
	}
	if err := sandbox.PrepareCheckout(dir); err != nil {
		fmt.Fprintf(os.Stderr, "spore: %v\n", err)
	}
	return env
}
