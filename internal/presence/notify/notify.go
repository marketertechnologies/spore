package notify

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/fleet"
)

// Options tune one pass.
type Options struct {
	// DryRun prints what would be sent and writes nothing.
	DryRun bool
	Out    io.Writer
}

// loginExpiryStages are the warnings before the login ends, in days,
// most urgent first.
var loginExpiryStages = []int{2, 7}

type pass struct {
	cfg   Config
	rec   *record
	now   time.Time
	first bool
	state *stateSignals
	errs  []error
}

func SendTest(c Config) error {
	return send(c, textTest)
}

// Run does one pass: read the signals, send the new ones, return. A
// project that cannot be read is reported in the error after the rest
// of the pass.
func Run(cfg Config, opt Options) error {
	dir, err := stateDir()
	if err != nil {
		return err
	}
	if !opt.DryRun {
		unlock, ok, err := lockRecord(dir)
		if err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		if !ok {
			fmt.Fprintln(opt.Out, "another pass is running; nothing done")
			return nil
		}
		defer unlock()
	}
	rec, first, err := loadRecord(dir, opt.DryRun)
	if rec == nil {
		return fmt.Errorf("sent record: %w", err)
	}
	p := &pass{cfg: cfg, rec: rec, now: time.Now(), first: first, state: newStateSignals()}
	if err != nil {
		p.errs = append(p.errs, err)
	}
	if first {
		rec.Started = p.now
	}

	// Ledgers before claims: a claim is written before its event, so
	// an event read here has its claim visible below.
	batches := p.readLedgers()
	login, errs := p.state.claims(p.now)
	p.errs = append(p.errs, errs...)
	for _, b := range batches {
		if err := p.state.markers(b.project, rec.Started, p.now); err != nil {
			p.errs = append(p.errs, err)
		}
	}
	for _, b := range batches {
		for _, e := range b.events {
			p.event(b.project, e)
		}
	}
	due := p.stateDue()
	if cfg.Enabled(KindLogin) || cfg.Enabled(KindLoginExpiry) {
		due = append(p.loginDue(login), due...)
	}
	p.release()
	rec.prune(p.now, p.state.live)

	if opt.DryRun {
		due = append(due, rec.Outbox...)
		for _, m := range due {
			if cfg.Enabled(m.Kind) {
				fmt.Fprintln(opt.Out, "would send:", m.Text)
			}
		}
		return errors.Join(p.errs...)
	}
	// Saved before the first send: a record that cannot be written
	// would repeat every message on every pass.
	if err := rec.save(dir); err != nil {
		return errors.Join(append(p.errs, fmt.Errorf("sent record: %w", err))...)
	}
	p.deliver(dir, due, opt.Out)
	return errors.Join(p.errs...)
}

// deliver sends the state messages, then the outbox, and records each
// one only once sent. It stops at the first failure: the rest would
// only wait out the same timeout, and all are retried next pass.
func (p *pass) deliver(dir string, due []message, out io.Writer) {
	queue := append([]message(nil), p.rec.Outbox...)
	for _, m := range append(due, queue...) {
		if !p.cfg.Enabled(m.Kind) {
			p.drop(m.Key)
			continue
		}
		if err := send(p.cfg, m.Text); err != nil {
			p.errs = append(p.errs, err)
			return
		}
		fmt.Fprintln(out, "sent:", m.Text)
		id := m.ID
		if id == "" {
			id = p.state.live[m.Key]
		}
		if !m.Ended {
			p.rec.Sent[m.Key] = sentEntry{ID: id, At: p.now}
		}
		p.drop(m.Key)
		if err := p.rec.save(dir); err != nil {
			p.errs = append(p.errs, fmt.Errorf("sent record: %w", err))
			return
		}
	}
	if err := p.rec.save(dir); err != nil {
		p.errs = append(p.errs, fmt.Errorf("sent record: %w", err))
	}
}

func (p *pass) drop(key string) {
	out := p.rec.Outbox[:0]
	for _, m := range p.rec.Outbox {
		if m.Key != key {
			out = append(out, m)
		}
	}
	p.rec.Outbox = out
}

type batch struct {
	project string
	events  []events.Event
}

// readLedgers reads each project's new events and moves its cursor. A
// first run only moves the cursors.
func (p *pass) readLedgers() []batch {
	base, err := events.BaseDir()
	if err != nil {
		p.errs = append(p.errs, err)
		return nil
	}
	dirs, err := os.ReadDir(base)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			p.errs = append(p.errs, errors.New("state dir unreadable"))
		}
		return nil
	}
	var out []batch
	seen := map[string]bool{}
	since := p.rec.Started.UTC().Truncate(time.Second)
	for _, d := range dirs {
		project := d.Name()
		if !d.IsDir() {
			continue
		}
		path := filepath.Join(base, project, events.FileName)
		_, errCur := os.Stat(path)
		_, errOld := os.Stat(path + ".1")
		if errors.Is(errCur, fs.ErrNotExist) && errors.Is(errOld, fs.ErrNotExist) {
			continue
		}
		seen[project] = true
		var cur *cursor
		if c, ok := p.rec.Cursors[project]; ok {
			cur = &c
		}
		evs, next, bad, err := readLedger(path, cur, since)
		if err != nil {
			var pe *fs.PathError
			if errors.As(err, &pe) {
				err = pe.Err
			}
			p.errs = append(p.errs, fmt.Errorf("%s: events unreadable: %w", clean(project), err))
			out = append(out, batch{project: project})
			continue
		}
		if bad > 0 {
			p.errs = append(p.errs, fmt.Errorf("%s: skipped %d corrupt event line(s)", clean(project), bad))
		}
		p.rec.Cursors[project] = next
		if p.first {
			evs = nil
		}
		out = append(out, batch{project: project, events: evs})
	}
	for project := range p.rec.Cursors {
		if !seen[project] {
			delete(p.rec.Cursors, project)
		}
	}
	return out
}

// event queues the message a ledger line calls for, and forgets the
// incidents it ends. Only the kind, slug and known fields are read,
// never the free text.
func (p *pass) event(project string, e events.Event) {
	if e.Slug == "" && e.Kind != events.CoordinatorCrash {
		return
	}
	// Too old to be news (the sender was off or unconfigured), though
	// it still ends earlier incidents.
	stale := p.now.Sub(e.TS) > outboxMaxAge
	id := project + "/" + e.Slug
	finished := prefixFinished + id
	queue := func(key, kind, text string) {
		if _, ok := p.rec.Sent[key]; ok || stale || !p.cfg.Enabled(kind) {
			return
		}
		if m := p.rec.queued(key); m != nil {
			m.Text, m.Ended, m.At = text, false, p.now
			return
		}
		p.rec.Outbox = append(p.rec.Outbox, message{Key: key, Kind: kind, Text: text, At: p.now})
	}
	// forget lets a task that moved on raise the same incident again.
	forget := func() {
		over := func(key string) bool {
			_, live := p.state.live[key]
			return !live && strings.HasPrefix(key, prefixEscalated+id+"/")
		}
		for key := range p.rec.Sent {
			if over(key) {
				p.rec.end(key)
			}
		}
		for _, m := range p.rec.Outbox {
			if over(m.Key) {
				p.rec.end(m.Key)
			}
		}
	}
	stamp := strconv.FormatInt(e.TS.Unix(), 10)

	switch e.Kind {
	case events.TaskStart:
		p.rec.end(finished)
		forget()
	case events.TaskDone:
		text := textFinished(project, e.Slug)
		if e.Fields["unmerged_discarded"] != "" {
			text = textClosedUnmerged(project, e.Slug)
		}
		queue(finished, KindFinished, text)
	case events.RolePhase:
		switch e.Detail {
		case string(fleet.PhaseDone):
			forget()
			queue(finished, KindFinished, textFinished(project, e.Slug))
		case string(fleet.PhaseEscalated):
			p.rec.end(finished)
			key := prefixEscalated + id + "/" + e.Fields["reviewer"] + "-" + e.Fields["reviewer_round"]
			queue(key, KindNeedsYou, textEscalated(project, e.Slug))
		default:
			p.rec.end(finished)
			forget()
		}
	case events.WorkerCrashLoop, events.RoleCrashLoop:
		key := "crashloop/" + id + "/" + e.Fields["role"] + "/" + stamp
		queue(key, KindNeedsYou, textCrashLoop(project, e.Slug))
	case events.CoordinatorCrash:
		key := prefixCrash + project
		// The claim is written just before the event, so an event well
		// after the sent claim is a later incident.
		if held, ok := p.rec.Sent[key]; ok && !stale && held.ID != "" {
			if nanos, err := strconv.ParseInt(held.ID, 10, 64); err == nil && e.TS.Sub(time.Unix(0, nanos)) > time.Minute {
				delete(p.rec.Sent, key)
			}
		}
		queue(key, KindNeedsYou, textCoordinatorCrash(project))
	}
}

// stateDue returns the live state incidents not yet sent.
func (p *pass) stateDue() []message {
	var due []message
	for key, m := range p.state.msgs {
		held, ok := p.rec.Sent[key]
		switch {
		case ok && held.ID == "":
			p.rec.Sent[key] = sentEntry{ID: m.ID, At: held.At}
		case ok && held.ID == m.ID:
		case p.state.history[key], !p.cfg.Enabled(m.Kind) && strings.HasPrefix(key, prefixEscalated):
			p.rec.Sent[key] = sentEntry{ID: m.ID, At: p.now}
		case p.rec.queued(key) == nil && p.cfg.Enabled(m.Kind):
			due = append(due, m)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].Key < due[j].Key })
	return due
}

// release forgets the incidents whose claim or marker is gone, so the
// next one is new.
func (p *pass) release() {
	for key, held := range p.rec.Sent {
		if _, live := p.state.live[key]; live || !p.state.known(key) {
			continue
		}
		claimed := key == keyUsageLimit || strings.HasPrefix(key, prefixCrash)
		rest, marked := strings.CutPrefix(key, prefixEscalated)
		project, _, _ := strings.Cut(rest, "/")
		if claimed || (marked && held.ID != "" && p.state.scanned[project]) {
			delete(p.rec.Sent, key)
		}
	}
}

// loginDue covers both login incidents. Logged out has two sources,
// the claim and `claude auth status`, and is one incident while either
// holds.
func (p *pass) loginDue(claim loginClaim) []message {
	claimID := claim.id
	st := fleet.HostLogin()
	if st.Masked {
		p.errs = append(p.errs, errors.New("login state unknown: the claude credentials file is not readable from here"))
	}
	var due []message

	held, ok := p.rec.Sent[keyLogin]
	switch live := claimID != "" || (st.Known && st.LoggedOut); {
	case live:
		switch {
		case !ok || (claimID != "" && held.ID != "" && held.ID != claimID):
			if p.cfg.Enabled(KindLogin) {
				due = append(due, message{Key: keyLogin, Kind: KindLogin, ID: claimID, Text: textLoggedOut})
			}
		case held.ID == "" && claimID != "":
			p.rec.Sent[keyLogin] = sentEntry{ID: claimID, At: held.At}
		}
		p.state.live[keyLogin] = claimID
	case ok && claim.err == nil && (st.Known || held.ID != ""):
		delete(p.rec.Sent, keyLogin)
	}

	if !st.Known || st.LoggedOut {
		if _, ok := p.rec.Sent[keyLoginExpiry]; ok {
			p.state.live[keyLoginExpiry] = ""
		}
		return due
	}
	stage := 0
	for _, days := range loginExpiryStages {
		if !st.ExpiresAt.IsZero() && st.ExpiresAt.Sub(p.now) <= time.Duration(days)*24*time.Hour {
			stage = days
			break
		}
	}
	if stage == 0 {
		delete(p.rec.Sent, keyLoginExpiry)
		return due
	}
	p.state.live[keyLoginExpiry] = ""
	if held, ok := p.rec.Sent[keyLoginExpiry]; ok {
		sentStage, at := parseExpiryID(held.ID)
		// A token refresh may move the expiry a little; a new login
		// moves it by more.
		if sentStage <= stage && st.ExpiresAt.Sub(at).Abs() < 24*time.Hour {
			return due
		}
	}
	if p.cfg.Enabled(KindLoginExpiry) {
		id := fmt.Sprintf("%d:%d", stage, st.ExpiresAt.Unix())
		due = append(due, message{Key: keyLoginExpiry, Kind: KindLoginExpiry, ID: id, Text: textLoginExpiry(st.ExpiresAt)})
	}
	return due
}

func parseExpiryID(id string) (int, time.Time) {
	a, b, _ := strings.Cut(id, ":")
	stage, _ := strconv.Atoi(a)
	unix, _ := strconv.ParseInt(b, 10, 64)
	return stage, time.Unix(unix, 0)
}
