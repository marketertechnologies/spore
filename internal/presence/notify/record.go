package notify

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/versality/spore/internal/events"
)

// record is the sender's own memory. Claims are released after a later
// successful turn, so it cannot use them to know what it already sent.
type record struct {
	Started time.Time         `json:"started"`
	Cursors map[string]cursor `json:"cursors,omitempty"`
	// Sent holds one entry per incident already sent.
	Sent map[string]sentEntry `json:"sent,omitempty"`
	// Outbox holds event messages not yet delivered. State signals are
	// not queued: they are read again on every pass while they last.
	Outbox []message `json:"outbox,omitempty"`
}

type sentEntry struct {
	// ID tells two incidents with one key apart (a claim's or marker's
	// write time); empty when only a ledger event reported it.
	ID string    `json:"id,omitempty"`
	At time.Time `json:"at"`
}

type message struct {
	Key  string    `json:"key"`
	Kind string    `json:"kind"`
	ID   string    `json:"id,omitempty"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
	// Ended is a queued message whose incident is over: it is still
	// delivered, but must not dedupe the next one.
	Ended bool `json:"ended,omitempty"`
}

const (
	sentMaxAge    = 90 * 24 * time.Hour
	sentMaxLen    = 2000
	outboxMaxAge  = 7 * 24 * time.Hour
	outboxMaxLen  = 100
	recordFile    = "notify.json"
	recordLock    = "notify.lock"
	recordCorrupt = "notify.json.corrupt"
)

// stateDir is <state dir>/spore/presence.
func stateDir() (string, error) {
	base, err := events.BaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "presence"), nil
}

// lockRecord keeps two passes from sending the same message. ok is
// false when another pass holds the lock.
func lockRecord(dir string) (unlock func(), ok bool, err error) {
	// The parent is the ledgers' state dir, with their mode.
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(filepath.Join(dir, recordLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true, nil
}

var errCorrupt = errors.New("the sent record was corrupt: starting over (no history is sent)")

// loadRecord returns the record and whether this is a first run. A
// corrupt one is set aside (kept when readOnly) and reported through
// errCorrupt, with a fresh record.
func loadRecord(dir string, readOnly bool) (*record, bool, error) {
	fresh := &record{Cursors: map[string]cursor{}, Sent: map[string]sentEntry{}}
	path := filepath.Join(dir, recordFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fresh, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	r := &record{}
	if json.Unmarshal(b, r) != nil || r.Started.IsZero() {
		if !readOnly {
			if err := os.Rename(path, filepath.Join(dir, recordCorrupt)); err != nil {
				return nil, false, err
			}
		}
		return fresh, true, errCorrupt
	}
	if r.Cursors == nil {
		r.Cursors = map[string]cursor{}
	}
	if r.Sent == nil {
		r.Sent = map[string]sentEntry{}
	}
	return r, false, nil
}

func (r *record) save(dir string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, recordFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, recordFile))
}

// queued returns the undelivered message for key, nil when none.
func (r *record) queued(key string) *message {
	for i := range r.Outbox {
		if r.Outbox[i].Key == key {
			return &r.Outbox[i]
		}
	}
	return nil
}

// end forgets that the incident under key was sent or is waiting to be.
func (r *record) end(key string) {
	delete(r.Sent, key)
	if m := r.queued(key); m != nil {
		m.Ended = true
	}
}

// prune bounds the record. Entries for incidents still live are kept
// whatever their age, else they would be sent again.
func (r *record) prune(now time.Time, live map[string]string) {
	var keys []string
	for k, e := range r.Sent {
		if _, ok := live[k]; ok {
			continue
		}
		if now.Sub(e.At) > sentMaxAge {
			delete(r.Sent, k)
			continue
		}
		keys = append(keys, k)
	}
	if over := len(r.Sent) - sentMaxLen; over > 0 {
		sort.Slice(keys, func(i, j int) bool { return r.Sent[keys[i]].At.Before(r.Sent[keys[j]].At) })
		for _, k := range keys[:min(over, len(keys))] {
			delete(r.Sent, k)
		}
	}
	out := r.Outbox[:0]
	for _, m := range r.Outbox {
		if now.Sub(m.At) <= outboxMaxAge {
			out = append(out, m)
		}
	}
	r.Outbox = out[max(0, len(out)-outboxMaxLen):]
}
