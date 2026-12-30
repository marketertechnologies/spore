package notify

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/versality/spore/internal/events"
)

// cursor marks how far into a project's ledger the sender has read.
// Timestamps have whole seconds and lines have no id, so the position
// is a byte offset into the generation whose first line hashes to
// Head, which a rotation does not change.
type cursor struct {
	Head string    `json:"head,omitempty"`
	Off  int       `json:"off,omitempty"`
	TS   time.Time `json:"ts"`
}

// ledgerLockWait bounds the wait for a writer's rotate plus append.
const ledgerLockWait = 2 * time.Second

// readLedger returns the events appended after cur and the new cursor,
// plus the count of complete lines that did not parse. Without a
// cursor it returns every event at or after since. A last line with no
// newline is left for the next pass.
func readLedger(path string, cur *cursor, since time.Time) ([]events.Event, cursor, int, error) {
	current, old, err := readGenerations(path)
	if err != nil {
		return nil, cursor{}, 0, err
	}
	var chunks [][]byte
	var after time.Time
	switch {
	case cur == nil:
		chunks, after = [][]byte{old, current}, since
	case cur.Head != "" && head(current) == cur.Head && len(current) >= cur.Off:
		chunks = [][]byte{current[cur.Off:]}
	case cur.Head != "" && head(old) == cur.Head && len(old) >= cur.Off:
		chunks = [][]byte{old[cur.Off:], current}
	default:
		// Rotated twice or replaced: fall back to the timestamps.
		chunks, after = [][]byte{old, current}, cur.TS
	}

	next := cursor{Head: head(current), Off: len(current)}
	if len(current) == 0 {
		next = cursor{Head: head(old), Off: len(old)}
	}
	if cur != nil {
		next.TS = cur.TS
	} else {
		next.TS = since
	}

	var out []events.Event
	bad := 0
	for _, chunk := range chunks {
		for _, line := range bytes.Split(chunk, []byte{'\n'}) {
			if len(line) == 0 {
				continue
			}
			var e events.Event
			if json.Unmarshal(line, &e) != nil || e.Kind == "" {
				bad++
				continue
			}
			if e.TS.After(next.TS) {
				next.TS = e.TS
			}
			if !e.TS.Before(after) {
				out = append(out, e)
			}
		}
	}
	return out, next, bad, nil
}

// readGenerations reads both ledger files under the writers' lock, cut
// after their last newline.
func readGenerations(path string) (current, old []byte, err error) {
	lock, err := os.Open(path + ".lock")
	switch {
	case err == nil:
		defer lock.Close()
		deadline := time.Now().Add(ledgerLockWait)
		for syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil {
			if time.Now().After(deadline) {
				return nil, nil, errors.New("events ledger stayed locked")
			}
			time.Sleep(20 * time.Millisecond)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, nil, err
	}
	if current, err = readComplete(path); err != nil {
		return nil, nil, err
	}
	old, err = readComplete(path + ".1")
	return current, old, err
}

func readComplete(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b[:bytes.LastIndexByte(b, '\n')+1], nil
}

func head(b []byte) string {
	i := bytes.IndexByte(b, '\n')
	if i < 0 {
		return ""
	}
	sum := sha256.Sum256(b[:i])
	return hex.EncodeToString(sum[:8])
}
