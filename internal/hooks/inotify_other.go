//go:build !linux

package hooks

import (
	"errors"
	"time"
)

func initPlatformWatcher(dirs []string) (inboxWaiter, error) {
	return nil, errors.New("inotify only supported on linux")
}

func newPlatformWatcher(dirs []string, timeout time.Duration) (inboxWaiter, error) {
	return initPlatformWatcher(dirs)
}
