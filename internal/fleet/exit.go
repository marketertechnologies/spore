package fleet

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/versality/spore/internal/callbudget"
)

// ErrNotInSession means ExitSelf was not run from a tmux pane.
var ErrNotInSession = errors.New("not running in a tmux pane")

// ErrCoordinatorSession means ExitSelf was run from a coordinator
// session, which is respawned in place and never killed.
var ErrCoordinatorSession = errors.New("refusing to kill a coordinator session")

// ErrNotOwnPane means $TMUX_PANE names a pane this process does not
// run under, so the target is not the caller's own session.
var ErrNotOwnPane = errors.New("$TMUX_PANE is not the pane this command runs in")

// Seams for tests.
var (
	exitPaneOwned = paneIsAncestor
)

// ExitSelf kills the tmux session this process runs in and returns its
// name. A worker or role pane is masked from the tmux socket, so its
// wrap-up message names `spore fleet exit`, which the sandbox floor
// excludes and so runs outside the pane's sandbox. $TMUX_PANE is under
// the caller's control, so the pane's process must be an ancestor of
// this one: a sandboxed command cannot aim the kill at another pane.
func ExitSelf() (string, error) {
	name := stopSelf()
	if name == "" {
		return "", ErrNotInSession
	}
	if name == CoordinatorSlug || strings.HasSuffix(name, "/"+CoordinatorSlug) {
		return name, ErrCoordinatorSession
	}
	if !exitPaneOwned(os.Getenv("TMUX_PANE")) {
		return name, ErrNotOwnPane
	}
	return name, stopKill(name)
}

// paneIsAncestor reports whether the process of tmux pane runs above
// this one. Any lookup failure counts as no.
func paneIsAncestor(pane string) bool {
	out, err := callbudget.Command("tmux", "display-message", "-p", "-t", pane, "#{pane_pid}").Output()
	if err != nil {
		return false
	}
	want, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || want <= 1 {
		return false
	}
	for pid, depth := os.Getppid(), 0; pid > 1 && depth < 64; depth++ {
		if pid == want {
			return true
		}
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return false
		}
		// The comm field may hold spaces; ppid is the second field after its ")".
		s := string(raw)
		i := strings.LastIndex(s, ")")
		if i < 0 {
			return false
		}
		fields := strings.Fields(s[i+1:])
		if len(fields) < 2 {
			return false
		}
		if pid, err = strconv.Atoi(fields[1]); err != nil {
			return false
		}
	}
	return false
}
