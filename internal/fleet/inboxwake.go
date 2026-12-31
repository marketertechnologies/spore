package fleet

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/versality/spore/internal/callbudget"
	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/statefile"
	"github.com/versality/spore/internal/task"
)

// Claude Code caps consecutive wakes by an asyncRewake hook: past the
// cap the watch-inbox output is parked (the message stays in
// inbox/inflight/), no further watcher starts, and later messages stay
// in the inbox. Only a typed line resets the cap and delivers the
// parked output, so the reconcile pass types one. See docs/alerts.md
// ("Inbox messages").

// inboxWakeMessage is the typed line. It must not end in ';' (see
// sendWakeVerified).
const inboxWakeMessage = "spore inbox wake: messages were waiting undelivered. Handle what is attached; any others arrive when you end this turn."

const (
	// inboxStuckAfter is how long a message waits before its pane
	// counts as stuck. A live watcher claims within seconds.
	inboxStuckAfter = 90 * time.Second
	// inboxWakeEvery spaces the wakes of one pane while the messages
	// it was woken for still wait; after inboxWakeQuick of them the
	// spacing grows to inboxWakeSlow, so a pane whose watcher never
	// runs costs one turn an hour and is still not abandoned.
	// A claimed message is woken for inboxWakeQuick times and then
	// left: a wake that can deliver it acks or requeues it, so one
	// still claimed is another session's and never will be.
	inboxWakeEvery = 5 * time.Minute
	inboxWakeQuick = 3
	inboxWakeSlow  = time.Hour
	// inboxIdleSettle separates the two captures that must agree
	// before a pane counts as idle.
	inboxIdleSettle = 1500 * time.Millisecond
)

// paneState is what tmux knows about a pane beyond its screen. Started
// is zero when the process start time cannot be read.
type paneState struct {
	InMode  bool
	Started time.Time
}

// Seams for tests; the send, sleep and failed-pane seams are shared
// with the usage-limit resume.
var (
	inboxWakeCapture = capturePaneStyled
	inboxWakeState   = tmuxPaneState
	inboxWakeSubmit  = submitTypedWake
)

type inboxWakeRecord struct {
	Files []string  `json:"files"`
	Last  time.Time `json:"last"`
	Count int       `json:"count"`
	// Tries counts the wakes each still claimed message has had.
	Tries map[string]int `json:"tries,omitempty"`
}

// wakeStuckInboxes types one wake line into each coordinator or worker
// pane of the project that has undelivered inbox messages while it
// sits idle at an empty input box, or submits the line an earlier pass
// typed there and could not. Role panes have no inbox and
// spore/pilot/ sessions belong to the operator.
func wakeStuckInboxes(projectRoot string, sessions []string, res *Result) {
	project, err := task.ProjectName(projectRoot)
	if err != nil {
		return
	}
	prefix := "spore/" + project + "/"
	for _, session := range sessions {
		slug, ok := strings.CutPrefix(session, prefix)
		if !ok || slug == "" || strings.Contains(slug, "/") || !isAgentSession(session) {
			continue
		}
		if err := wakeStuckInbox(projectRoot, session, slug, res); err != nil {
			res.warn(fmt.Sprintf("inbox wake %s: %v", slug, err))
		}
	}
}

func wakeStuckInbox(projectRoot, session, slug string, res *Result) error {
	var inbox string
	var err error
	if session == CoordinatorSessionName(projectRoot) {
		inbox, err = task.CoordinatorInboxDirForProject(projectRoot)
	} else {
		inbox, err = task.InboxDirForProject(projectRoot, slug)
	}
	if err != nil {
		return err
	}
	now := nowFunc()
	// Cheap look first: most panes have nothing waiting.
	if unclaimed, claimed := stuckMessages(inbox, time.Time{}, now); len(unclaimed)+len(claimed) == 0 {
		return nil
	}
	state, ok := inboxWakeState(session)
	if !ok || state.InMode {
		return nil
	}
	unclaimed, claimed := stuckMessages(inbox, state.Started, now)

	dir, err := inboxWakeDir(projectRoot)
	if err != nil {
		return err
	}
	defer dir.Close()
	name := slug + ".json"
	rec := loadInboxWake(dir, name)
	files := unclaimed
	for _, f := range claimed {
		if rec.Tries[f] < inboxWakeQuick {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil
	}
	// A wake that drained its messages ends the episode; new ones
	// stuck later start over.
	if !slices.ContainsFunc(files, func(f string) bool { return slices.Contains(rec.Files, f) }) {
		rec = inboxWakeRecord{Tries: rec.Tries}
	}
	every := inboxWakeEvery
	if rec.Count >= inboxWakeQuick {
		every = inboxWakeSlow
	}
	if rec.Count > 0 && now.Sub(rec.Last) < every {
		return nil
	}

	unsent, idle := paneIdle(session)
	if !idle || stoppedByAccount(session, state.Started) || stopped(res) {
		return nil
	}
	prev := rec
	tries := map[string]int{}
	for _, f := range claimed {
		tries[f] = rec.Tries[f] + 1
	}
	rec = inboxWakeRecord{Files: files, Last: now, Count: rec.Count + 1, Tries: tries}
	// Saved before typing: a pass that dies mid-send must not type
	// again on the next tick.
	if err := saveInboxWake(dir, name, rec); err != nil {
		return err
	}
	send, detail := resumeSend, "typed a wake line"
	if unsent {
		// An earlier send left the line in the box: typing again
		// would double it.
		send, detail = inboxWakeSubmit, "submitted the typed wake line"
	}
	delivered, err := send(session, inboxWakeMessage)
	switch {
	case err != nil:
		detail = "wake failed: " + err.Error()
	case !delivered:
		// The input box went away before anything was typed.
		return saveInboxWake(dir, name, prev)
	}
	task.RecordEvent(projectRoot, events.Event{Kind: events.InboxWake, Slug: slug, Detail: detail, Fields: map[string]string{
		"session": session,
		"waiting": strconv.Itoa(len(files)),
		"attempt": strconv.Itoa(rec.Count),
	}})
	return err
}

// stuckMessages lists the messages waiting longer than inboxStuckAfter:
// unclaimed ones by the time they were written, claimed ones
// (inflight/<session>/) by the last claim into their dir. A claim older
// than the pane's process belongs to an agent that is gone (respawn):
// no wake delivers it.
func stuckMessages(inbox string, started, now time.Time) (unclaimed, claimed []string) {
	old := func(t time.Time) bool { return now.Sub(t) >= inboxStuckAfter }
	// A requeued message keeps its identity across the rename.
	name := func(e os.DirEntry) string { return strings.TrimPrefix(e.Name(), "redeliver-") }
	for _, e := range jsonFiles(inbox) {
		if info, err := e.Info(); err == nil && old(info.ModTime()) {
			unclaimed = append(unclaimed, name(e))
		}
	}
	root := filepath.Join(inbox, "inflight")
	dirs, _ := os.ReadDir(root)
	for _, d := range dirs {
		info, err := d.Info()
		if err != nil || !d.IsDir() || !old(info.ModTime()) {
			continue
		}
		if !started.IsZero() && info.ModTime().Before(started.Add(-2*time.Second)) {
			continue
		}
		for _, e := range jsonFiles(filepath.Join(root, d.Name())) {
			claimed = append(claimed, name(e))
		}
	}
	return unclaimed, claimed
}

func jsonFiles(dir string) []os.DirEntry {
	entries, _ := os.ReadDir(dir)
	return slices.DeleteFunc(entries, func(e os.DirEntry) bool {
		return !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json")
	})
}

// inboxWakeDir is <project state dir>/fleet/inbox-wake. Agents can
// write there and the reconcile pass runs outside their sandbox.
func inboxWakeDir(projectRoot string) (*os.Root, error) {
	state, err := task.StateDirForProject(projectRoot)
	if err != nil {
		return nil, err
	}
	return statefile.Make(filepath.Dir(state), 0o755, filepath.Base(state), "fleet", "inbox-wake")
}

// loadInboxWake reads a missing, damaged or planted record as empty;
// the next save replaces it.
func loadInboxWake(dir *os.Root, name string) inboxWakeRecord {
	var rec inboxWakeRecord
	if b, err := statefile.Read(dir, name, 1<<20); err == nil && json.Unmarshal(b, &rec) != nil {
		return inboxWakeRecord{}
	}
	return rec
}

func saveInboxWake(dir *os.Root, name string, rec inboxWakeRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return statefile.Write(dir, name, b, 0o600)
}

// stoppedByAccount reports a pane whose StopFailure hook recorded a
// usage limit or login error since its process started. The record goes
// with the pane's next successful turn.
func stoppedByAccount(session string, started time.Time) bool {
	recs, _ := resumeFailed()
	for _, r := range recs {
		if r.Session == session && (started.IsZero() || !r.Ts.Before(started)) {
			return true
		}
	}
	return false
}

// paneIdle reports whether session sits at its input box with no turn
// running, no menu, and no usage-limit or login banner, on two captures
// that agree. The box is empty, or (unsent) holds only a wake line that
// was never submitted.
func paneIdle(session string) (unsent, ok bool) {
	first, unsent, ok := idleTranscript(session)
	if !ok {
		return false, false
	}
	resumeSleep(inboxIdleSettle)
	second, again, ok := idleTranscript(session)
	return unsent, ok && first == second && unsent == again
}

// idleTranscript returns the transcript above the input box of an idle
// pane.
func idleTranscript(session string) (above string, unsent, ok bool) {
	styled, err := inboxWakeCapture(session)
	if err != nil {
		return "", false, false
	}
	lines := parseStyled(styled)
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = l.text()
	}
	screen := strings.Join(plain, "\n")
	prompt := lastPromptLine(plain)
	if prompt < 1 || menuOnScreen(screen) || !isBoxTop(plain[prompt-1]) {
		return "", false, false
	}
	// The box must be closed by its lower rule.
	end := prompt
	for ; end < len(plain) && !isRuleLine(plain[end]); end++ {
	}
	if end == len(plain) {
		return "", false, false
	}
	if !boxEmpty(lines[prompt:end]) {
		if !boxHoldsWake(plain[prompt:end]) {
			return "", false, false
		}
		unsent = true
	}
	for _, l := range plain[end+1:] {
		if strings.Contains(l, "to interrupt") {
			return "", false, false
		}
	}
	above = strings.Join(plain[:prompt-1], "\n")
	if accountBanner(above) {
		return "", false, false
	}
	return above, unsent, true
}

// isBoxTop reports whether line is the input box's upper rule. A named
// session (/rename, --name) has its name in it, followed by a space and
// one rule character; a long name leaves no rule to its left.
func isBoxTop(line string) bool {
	return isRuleLine(line) || strings.HasSuffix(strings.TrimRight(line, " "), " \u2500")
}

// boxHoldsWake reports whether the input box lines, prompt glyph first,
// hold the wake line and nothing else, however it wrapped.
func boxHoldsWake(box []string) bool {
	squash := func(s string) string { return strings.Join(strings.Fields(s), "") }
	return squash(strings.Join(box, "")) == squash(string(inputPromptRune)+inboxWakeMessage)
}

// accountBanner reports whether the last turn ended on a usage limit or
// login error: the result line (U+23BF) under the newest prompt or
// reply says so. Prose that mentions a limit is not one.
func accountBanner(transcript string) bool {
	lines := strings.Split(transcript, "\n")
	var block []string
	for i := len(lines) - 1; i >= 0 && len(block) < 8; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" || isRuleLine(l) {
			continue
		}
		if strings.HasPrefix(l, "●") || strings.HasPrefix(l, string(inputPromptRune)) {
			break
		}
		block = append(block, l)
		if strings.HasPrefix(l, "⎿") {
			slices.Reverse(block)
			t := strings.ToLower(strings.Join(block, " "))
			return strings.Contains(t, "please run /login") ||
				strings.Contains(t, "limit") && (strings.Contains(t, "reset") || strings.Contains(t, "continuing automatically"))
		}
	}
	return false
}

// styledRune is one screen cell with the two attributes that tell
// Claude Code's ghost text (faint) and cursor (inverse) from typing.
type styledRune struct {
	r              rune
	faint, inverse bool
}

type styledLine []styledRune

func (l styledLine) text() string {
	var b strings.Builder
	for _, c := range l {
		b.WriteRune(c.r)
	}
	return b.String()
}

// boxEmpty reports whether the input box lines, prompt glyph first,
// hold nothing typed: only blanks, faint ghost text (the placeholder or
// a suggestion) and the cursor, which sits on a blank or on the ghost
// text's first character.
func boxEmpty(box []styledLine) bool {
	var cells []styledRune
	for _, l := range box {
		for _, c := range l {
			if !unicode.IsSpace(c.r) {
				cells = append(cells, c)
			}
		}
	}
	if len(cells) == 0 || cells[0].r != inputPromptRune {
		return false
	}
	for i, c := range cells[1:] {
		ghostCursor := i == 0 && c.inverse && len(cells) > 2 && cells[2].faint
		if !c.faint && !ghostCursor {
			return false
		}
	}
	return true
}

// parseStyled splits a `capture-pane -e` capture into cells. The
// attributes carry across lines; other escape sequences are dropped.
func parseStyled(capture string) []styledLine {
	var lines []styledLine
	var line styledLine
	var faint, inverse bool
	rs := []rune(capture)
	for i := 0; i < len(rs); i++ {
		switch {
		case rs[i] == '\n':
			lines, line = append(lines, line), nil
		case rs[i] != 0x1b:
			line = append(line, styledRune{rs[i], faint, inverse})
		case i+1 < len(rs) && rs[i+1] == '[':
			j := i + 2
			for j < len(rs) && (rs[j] < 0x40 || rs[j] > 0x7e) {
				j++
			}
			if j < len(rs) && rs[j] == 'm' {
				faint, inverse = applySGR(string(rs[i+2:j]), faint, inverse)
			}
			i = j
		case i+1 < len(rs) && rs[i+1] == ']':
			// OSC (hyperlinks): ends at BEL or ESC \.
			j := i + 2
			for j < len(rs) && rs[j] != 0x07 && rs[j] != 0x1b {
				j++
			}
			if j < len(rs) && rs[j] == 0x1b {
				j++
			}
			i = j
		}
	}
	return append(lines, line)
}

func applySGR(params string, faint, inverse bool) (bool, bool) {
	ps := strings.Split(params, ";")
	for i := 0; i < len(ps); i++ {
		switch ps[i] {
		case "", "0":
			faint, inverse = false, false
		case "2":
			faint = true
		case "22":
			faint = false
		case "7":
			inverse = true
		case "27":
			inverse = false
		case "38", "48", "58":
			// Extended color: skip its arguments (5;n or 2;r;g;b).
			if i+1 < len(ps) && ps[i+1] == "5" {
				i += 2
			} else if i+1 < len(ps) && ps[i+1] == "2" {
				i += 4
			}
		}
	}
	return faint, inverse
}

func capturePaneStyled(session string) (string, error) {
	out, err := callbudget.Command("tmux", "capture-pane", "-p", "-e", "-t", session).Output()
	return strings.TrimRight(string(out), "\n"), err
}

func tmuxPaneState(session string) (paneState, bool) {
	out, err := callbudget.Command("tmux", "display-message", "-p", "-t", session, "#{pane_in_mode} #{pane_pid}").Output()
	if err != nil {
		return paneState{}, false
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return paneState{}, false
	}
	return paneState{InMode: f[0] != "0", Started: processStart(f[1])}, true
}

// processStart reads pid's start time from /proc (Linux; zero
// elsewhere). Start ticks are USER_HZ, 100 on Linux.
func processStart(pid string) time.Time {
	stat, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return time.Time{}
	}
	// Fields after the parenthesised command name, which may hold
	// spaces; starttime is the 20th of them.
	f := strings.Fields(string(stat)[strings.LastIndex(string(stat), ")")+1:])
	if len(f) < 20 {
		return time.Time{}
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return time.Time{}
	}
	sys, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, l := range strings.Split(string(sys), "\n") {
		if v, found := strings.CutPrefix(l, "btime "); found {
			boot, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				break
			}
			return time.Unix(boot, 0).Add(time.Duration(ticks) * 10 * time.Millisecond)
		}
	}
	return time.Time{}
}
