package notify

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/task"
)

// claimWriteGrace covers the gap between a claim's create and its
// write, where its write time is not final yet.
const claimWriteGrace = 5 * time.Second

// stateSignals are the incidents that are on disk for as long as they
// last: alert claims and escalation markers.
type stateSignals struct {
	// live maps an incident key to the write time of its file.
	live map[string]string
	// unknown holds keys and key prefixes whose source could not be
	// read, so their absence from live means nothing.
	unknown []string
	msgs    map[string]message
	// history marks keys that predate the first run, or are too old to
	// be news; they are recorded without being sent.
	history map[string]bool
	// scanned holds the projects whose markers were listed: only
	// their missing markers are known to be gone.
	scanned map[string]bool
}

const (
	keyLogin        = "login"
	keyLoginExpiry  = "login-expiry"
	keyUsageLimit   = "usage-limit"
	prefixCrash     = "coordinator-crash/"
	prefixFinished  = "finished/"
	prefixEscalated = "escalated/"
)

func newStateSignals() *stateSignals {
	return &stateSignals{live: map[string]string{}, msgs: map[string]message{},
		history: map[string]bool{}, scanned: map[string]bool{}}
}

func (s *stateSignals) known(key string) bool {
	for _, u := range s.unknown {
		if key == u || (strings.HasSuffix(u, "/") && strings.HasPrefix(key, u)) {
			return false
		}
	}
	return true
}

var errClaimBusy = errors.New("claim still being written")

// claim returns a claim file's id, "" when the claim is not held.
func claim(path string, now time.Time) (string, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	if fi.Size() == 0 && now.Sub(fi.ModTime()) < claimWriteGrace {
		return "", errClaimBusy
	}
	return strconv.FormatInt(fi.ModTime().UnixNano(), 10), nil
}

// loginClaim is the `login` alert claim: id is "" when not held, err
// non-nil when that could not be told.
type loginClaim struct {
	id  string
	err error
}

// claims reads the alert claims. The login claim is returned apart:
// it is one of the two sources of the logged-out incident.
func (s *stateSignals) claims(now time.Time) (login loginClaim, errs []error) {
	dir := hooks.AlertsDir()
	if dir == "" {
		err := errors.New("alerts: no state dir")
		s.unknown = append(s.unknown, keyUsageLimit, prefixCrash)
		return loginClaim{err: err}, []error{err}
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.unknown = append(s.unknown, keyUsageLimit, prefixCrash)
		return loginClaim{err: err}, []error{errors.New("alerts: claims dir unreadable")}
	}

	login.id, login.err = claim(filepath.Join(dir, string(hooks.AlertLogin)), now)
	if login.err != nil && !errors.Is(login.err, errClaimBusy) {
		errs = append(errs, errors.New("alerts: login claim unreadable"))
	}
	switch id, err := claim(filepath.Join(dir, string(hooks.AlertUsageLimit)), now); {
	case err != nil:
		s.unknown = append(s.unknown, keyUsageLimit)
		if !errors.Is(err, errClaimBusy) {
			errs = append(errs, errors.New("alerts: usage-limit claim unreadable"))
		}
	case id != "":
		s.live[keyUsageLimit] = id
		s.msgs[keyUsageLimit] = message{Key: keyUsageLimit, Kind: KindUsageLimit, ID: id, Text: textUsageLimit(limitReset(entries, now))}
	}

	crashPrefix := string(hooks.AlertCoordinatorCrash) + "@"
	for _, e := range entries {
		project, ok := strings.CutPrefix(e.Name(), crashPrefix)
		if !ok {
			continue
		}
		key := prefixCrash + project
		id, err := claim(filepath.Join(dir, e.Name()), now)
		if err != nil {
			s.unknown = append(s.unknown, key)
			if !errors.Is(err, errClaimBusy) {
				errs = append(errs, fmt.Errorf("%s: coordinator crash claim unreadable", clean(project)))
			}
			continue
		}
		if id != "" {
			s.live[key] = id
			s.msgs[key] = message{Key: key, Kind: KindNeedsYou, ID: id, Text: textCoordinatorCrash(project)}
		}
	}
	return login, errs
}

// limitReset is the latest reset still ahead among the projects that
// claimed the usage limit, zero when none is known.
func limitReset(entries []fs.DirEntry, now time.Time) time.Time {
	var reset time.Time
	for _, e := range entries {
		project, ok := strings.CutPrefix(e.Name(), string(hooks.AlertUsageLimit)+"@")
		if !ok {
			continue
		}
		if s, ok := hooks.LoadLimitResume(project); ok && s.ResetAt.After(now) && s.ResetAt.After(reset) {
			reset = s.ResetAt
		}
	}
	return reset
}

// markers reads the escalation markers of one project's role tasks. A
// project whose root is unrecorded or absent is left unscanned.
func (s *stateSignals) markers(project string, started, now time.Time) error {
	path, err := events.Path(project)
	if err != nil {
		return nil
	}
	recorded, err := os.ReadFile(filepath.Join(filepath.Dir(path), events.RootFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: project root unreadable", clean(project))
	}
	root := strings.TrimSpace(string(recorded))
	if root == "" {
		return nil
	}
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("%s: project root unreadable", clean(project))
	}
	prefix := prefixEscalated + project + "/"
	tasks, err := os.ReadDir(filepath.Join(root, task.RoleTaskRoot))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: role tasks unreadable", clean(project))
	}
	s.scanned[project] = true
	var errs []error
	for _, t := range tasks {
		slug := t.Name()
		if !t.IsDir() {
			continue
		}
		dir := filepath.Join(task.RoleTaskDir(root, slug), "state")
		files, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			s.unknown = append(s.unknown, prefix+slug+"/")
			errs = append(errs, fmt.Errorf("%s: %s: task state unreadable", clean(project), clean(slug)))
			continue
		}
		for _, f := range files {
			round, ok := strings.CutPrefix(f.Name(), "escalated-")
			if !ok {
				continue
			}
			fi, err := f.Info()
			if err != nil {
				continue
			}
			key := prefix + slug + "/" + round
			id := strconv.FormatInt(fi.ModTime().UnixNano(), 10)
			s.live[key] = id
			s.msgs[key] = message{Key: key, Kind: KindNeedsYou, ID: id, Text: textEscalated(project, slug)}
			s.history[key] = fi.ModTime().Before(started) || now.Sub(fi.ModTime()) > outboxMaxAge
		}
	}
	return errors.Join(errs...)
}
