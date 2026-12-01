package fleet

import (
	"errors"
	"strings"
)

// ErrNotInSession means ExitSelf was not run from a tmux pane.
var ErrNotInSession = errors.New("not running in a tmux pane")

// ErrCoordinatorSession means ExitSelf was run from a coordinator
// session, which is respawned in place and never killed.
var ErrCoordinatorSession = errors.New("refusing to kill a coordinator session")

// ExitSelf kills the tmux session this process runs in and returns its
// name. A worker or role pane is masked from the tmux socket, so its
// wrap-up message names `spore fleet exit`, which the sandbox floor
// excludes and so runs outside the pane's sandbox.
func ExitSelf() (string, error) {
	name := stopSelf()
	if name == "" {
		return "", ErrNotInSession
	}
	if name == CoordinatorSlug || strings.HasSuffix(name, "/"+CoordinatorSlug) {
		return name, ErrCoordinatorSession
	}
	return name, stopKill(name)
}
