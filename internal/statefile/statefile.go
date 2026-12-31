// Package statefile reads and writes state for a process that runs
// outside the sandbox in a dir sandboxed agents can write: a planted
// symlink or FIFO must neither steer its writes nor stall its reads.
package statefile

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// ErrUnsafe marks an entry that is not what the writer left there.
var ErrUnsafe = errors.New("statefile: not safe to use")

// Open returns the dir base/parts. No part may be a symlink; base
// itself may be, since agents cannot replace it.
func Open(base string, parts ...string) (*os.Root, error) {
	return open(base, 0, parts)
}

// Make is Open that creates what is missing, parts with perm.
func Make(base string, perm fs.FileMode, parts ...string) (*os.Root, error) {
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	return open(base, perm, parts)
}

// open walks one part at a time: each handle is an os.Root, so a dir
// swapped for a link after its check still cannot lead out of base.
func open(base string, perm fs.FileMode, parts []string) (*os.Root, error) {
	dir, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		next, err := child(dir, part, perm)
		_ = dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func child(dir *os.Root, name string, perm fs.FileMode) (*os.Root, error) {
	if perm != 0 {
		if err := dir.Mkdir(name, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	fi, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrUnsafe, name)
	}
	return dir.OpenRoot(name)
}

// Read returns the content of the regular file name, at most max bytes.
func Read(dir *os.Root, name string, max int64) ([]byte, error) {
	f, err := openRegular(dir, name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrUnsafe, name, max)
	}
	return b, nil
}

// Write replaces name atomically through a temp file of a fresh name,
// so nothing planted is written through.
func Write(dir *os.Root, name string, b []byte, perm fs.FileMode) error {
	tmp := "." + name + "." + rand.Text()
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Remove(tmp) }()
	_, err = f.Write(b)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return dir.Rename(tmp, name)
}

// OpenLock opens, creating it, the file to flock.
func OpenLock(dir *os.Root, name string) (*os.File, error) {
	return openRegular(dir, name, os.O_RDWR|os.O_CREATE, 0o600)
}

func openRegular(dir *os.Root, name string, flag int, perm fs.FileMode) (*os.File, error) {
	notRegular := fmt.Errorf("%w: %s is not a regular file", ErrUnsafe, name)
	fi, err := dir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE != 0:
	case err != nil:
		return nil, err
	case !fi.Mode().IsRegular():
		return nil, notRegular
	}
	// Non-blocking: a FIFO swapped in after the check must not stall.
	f, err := dir.OpenFile(name, flag|syscall.O_NONBLOCK, perm)
	if err != nil {
		return nil, err
	}
	if fi, err = f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.Join(notRegular, err)
	}
	return f, nil
}
