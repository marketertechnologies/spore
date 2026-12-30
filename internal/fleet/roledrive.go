package fleet

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/versality/spore/internal/callbudget"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/task"
)

// DriveRoleLoop advances the role-loop state machine for slug by one
// tick. It is idempotent and side-effecting:
//
//   - On first call, copies tasks/<slug>.md (frontmatter stripped) to
//     .spore/<slug>/spec.md.
//   - Reads the derived snapshot.
//   - Keeps the role panes the phase expects alive (engineer always,
//     plus reviewer A or B in review phases) via ensureRolePane: a
//     missing session is spawned, a session whose agent died is
//     killed and respawned, capped per role per round.
//   - Reaps reviewer A when the loop transitions into B (A's pane is
//     no longer needed once it has approved).
//   - When the snapshot is engineer-revise-*, sends a tmux send-keys
//     wake to the engineer pane pointing at the latest verdict file.
//     A delivery marker guards against re-sending the same verdict.
//   - When the snapshot is review-A / review-B and the reviewer has
//     already issued a verdict (round >= 1), sends the same style of
//     wake to the reviewer pane pointing at the latest engineer
//     response. Round 0 is skipped: a freshly spawned reviewer starts
//     from its role body.
//   - When the snapshot is PhaseDone, writes a synthesized summary at
//     .spore/<slug>/summary.md (idempotent: skip if file already
//     exists).
//   - When the snapshot is PhaseEscalated, leaves panes alive and,
//     until the engineer answers the final verdict, wakes it once for
//     a fix pass at the high/medium comments. No reviewer is woken.
//   - Bounces any role file that fails validation back to its author
//     (see bounceInvalidRoleFiles). Runs after the spawn pass so the
//     owning pane is up to receive the wake.
//   - Tells the coordinator when the active role stalls (see
//     checkRoleStall).
//   - With pr_flow = "draft" in the host-side github.toml, mirrors new
//     round files to the task's draft PR (see mirrorGitHub); the done
//     notice then comes from the mirror, carrying the PR url.
//
// Returns the snapshot observed after side effects.
func DriveRoleLoop(projectRoot, tasksDir, slug string) (Snapshot, error) {
	// Checked before anything touches .spore/<slug>/, so a refused
	// drive on a generic or non-active task leaves no role state behind.
	if err := task.RequireActiveRoleLoop(tasksDir, slug); err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: %w", slug, err)
	}
	unlock, err := lockRoleDrive(projectRoot, slug)
	if errors.Is(err, errLockHeld) {
		// A drive, reopen or force-approve holds the slug: report only.
		snap, err := DeriveSnapshot(projectRoot, slug)
		snap.DriveSkipped = err == nil
		return snap, err
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: %w", slug, err)
	}
	defer unlock()
	if err := task.CacheSpecFromTaskFile(projectRoot, tasksDir, slug); err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: cache spec: %w", slug, err)
	}
	if err := task.EnsureLegacyMarker(projectRoot, slug); err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: legacy marker: %w", slug, err)
	}
	if err := task.EnsureOrderExemptMarker(projectRoot, slug); err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: order-exempt marker: %w", slug, err)
	}
	if err := task.EnsureGradeExemptMarker(projectRoot, slug); err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: grade-exempt marker: %w", slug, err)
	}
	// Own the worktree precondition explicitly. The role panes cwd
	// into <projectRoot>/.worktrees/<slug>/; without this call the
	// loop would rely on the homogeneous fleet's task.Ensure to add
	// the worktree, which is gated off for role-looped slugs.
	if _, err := task.EnsureWorktree(tasksDir, slug); err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: ensure worktree: %w", slug, err)
	}
	snap, err := DeriveSnapshot(projectRoot, slug)
	if err != nil {
		return Snapshot{}, fmt.Errorf("drive %s: snapshot: %w", slug, err)
	}
	recordRoleProgress(projectRoot, slug, snap)

	prFlow := githubFlow(projectRoot)
	engineer := EngineerSpec(projectRoot, slug)
	engineer.TasksDir = tasksDir
	switch snap.Phase {
	case PhaseEngineerInitial, PhaseEngineerReviseA, PhaseEngineerReviseB:
		if err := ensureRolePane(engineer, snap.EngineerRound); err != nil {
			return snap, fmt.Errorf("drive %s: ensure engineer: %w", slug, err)
		}
		if snap.Phase != PhaseEngineerInitial {
			if err := wakeEngineer(projectRoot, slug, snap); err != nil {
				return snap, fmt.Errorf("drive %s: wake engineer: %w", slug, err)
			}
		}
	case PhaseReviewA, PhaseReviewB:
		if snap.Phase == PhaseReviewB {
			// A approved; tear down A's pane and bring B up. Engineer
			// stays alive across the handover.
			if _, err := ReapRole(ReviewerSpec(projectRoot, slug, task.ReviewerA)); err != nil {
				return snap, fmt.Errorf("drive %s: reap reviewer A: %w", slug, err)
			}
		}
		if err := ensureRolePane(engineer, snap.EngineerRound); err != nil {
			return snap, fmt.Errorf("drive %s: ensure engineer: %w", slug, err)
		}
		reviewer := ReviewerSpec(projectRoot, slug, snap.CurrentReviewer)
		reviewer.TasksDir = tasksDir
		if snap.Check == task.CheckPending {
			// A fresh reviewer starts reviewing on spawn, so round 0
			// is not spawned at all; a live one is kept but not woken.
			if snap.ReviewerRound >= 1 {
				if err := ensureRolePane(reviewer, snap.ReviewerRound); err != nil {
					return snap, fmt.Errorf("drive %s: ensure reviewer %s: %w", slug, snap.CurrentReviewer, err)
				}
			}
			if err := wakeEngineerForCheck(projectRoot, slug, snap); err != nil {
				return snap, fmt.Errorf("drive %s: wake engineer for check: %w", slug, err)
			}
			break
		}
		if err := ensureRolePane(reviewer, snap.ReviewerRound); err != nil {
			return snap, fmt.Errorf("drive %s: ensure reviewer %s: %w", slug, snap.CurrentReviewer, err)
		}
		if err := wakeReviewer(projectRoot, slug, snap); err != nil {
			return snap, fmt.Errorf("drive %s: wake reviewer %s: %w", slug, snap.CurrentReviewer, err)
		}
	case PhaseDone:
		if err := writeSummary(projectRoot, slug); err != nil {
			return snap, fmt.Errorf("drive %s: write summary: %w", slug, err)
		}
		if err := clearEscalationMarkers(projectRoot, slug, ""); err != nil {
			return snap, fmt.Errorf("drive %s: clear escalation markers: %w", slug, err)
		}
		created, err := writeReadyMarker(projectRoot, slug)
		if err != nil {
			return snap, fmt.Errorf("drive %s: write ready marker: %w", slug, err)
		}
		if created && !prFlow {
			notifyRoleLoop(projectRoot, fmt.Sprintf("%s: done", slug))
		}
		// Operator wants the panes torn down once the branch is
		// ready; leaving them alive only re-spends tokens.
		_, _ = ReapRole(EngineerSpec(projectRoot, slug))
		_, _ = ReapRole(ReviewerSpec(projectRoot, slug, task.ReviewerA))
		_, _ = ReapRole(ReviewerSpec(projectRoot, slug, task.ReviewerB))
	case PhaseEscalated:
		// Leave panes alive per spec: the operator inspects. Drop a
		// marker so the waybar chip can surface the escalation. The
		// marker goes first: DeriveSnapshot reads it to account for
		// the fix pass woken below.
		created, err := writeEscalationMarker(projectRoot, slug, snap)
		if err != nil {
			return snap, fmt.Errorf("drive %s: write escalation marker: %w", slug, err)
		}
		if created {
			notifyRoleLoop(projectRoot, fmt.Sprintf("%s: escalated (reviewer %s, round %d); engineer asked to address the high/medium comments once, operator intervention required",
				slug, snap.CurrentReviewer, snap.ReviewerRound))
		}
		if snap.EscalationFixPending {
			if err := ensureRolePane(engineer, snap.EngineerRound); err != nil {
				return snap, fmt.Errorf("drive %s: ensure engineer: %w", slug, err)
			}
			if err := wakeEngineer(projectRoot, slug, snap); err != nil {
				return snap, fmt.Errorf("drive %s: wake engineer: %w", slug, err)
			}
		}
	}

	if prFlow {
		mirrorGitHub(projectRoot, tasksDir, slug, snap)
	}
	if err := bounceInvalidRoleFiles(projectRoot, slug); err != nil {
		return snap, fmt.Errorf("drive %s: bounce invalid files: %w", slug, err)
	}
	if spec, round, expected, ok := activeRole(projectRoot, slug, snap); ok {
		if err := checkRoleStall(spec, round, expected, roleStallWindow(projectRoot)); err != nil {
			return snap, fmt.Errorf("drive %s: stall check: %w", slug, err)
		}
	}
	return snap, nil
}

// activeRole names the role that owns the next file write in snap,
// its completed-round count, and the file it is expected to write.
// ok is false in terminal phases.
func activeRole(projectRoot, slug string, snap Snapshot) (RoleSpawnSpec, int, string, bool) {
	switch snap.Phase {
	case PhaseEngineerInitial, PhaseEngineerReviseA, PhaseEngineerReviseB:
		return EngineerSpec(projectRoot, slug), snap.EngineerRound,
			task.EngineerResponsePath(projectRoot, slug, snap.EngineerRound+1), true
	case PhaseReviewA, PhaseReviewB:
		if snap.Check == task.CheckPending {
			return EngineerSpec(projectRoot, slug), snap.EngineerRound,
				task.CheckPassPath(projectRoot, slug, snap.EngineerRound, snap.CheckSHA), true
		}
		return ReviewerSpec(projectRoot, slug, snap.CurrentReviewer), snap.ReviewerRound,
			task.ReviewPath(projectRoot, slug, snap.CurrentReviewer, snap.ReviewerRound+1), true
	case PhaseEscalated:
		if snap.EscalationFixPending {
			return EngineerSpec(projectRoot, slug), snap.EngineerRound,
				task.EngineerResponsePath(projectRoot, slug, snap.EngineerRound+1), true
		}
	}
	return RoleSpawnSpec{}, 0, "", false
}

// wakeEngineer nudges the engineer pane with the path of the latest
// reviewer verdict, so the agent picks the revision round up without
// waiting on a manual prompt. Delivery and idempotency live in
// wakeSession.
func wakeEngineer(projectRoot, slug string, snap Snapshot) error {
	if snap.CurrentReviewer == "" || snap.ReviewerRound < 1 {
		return nil
	}
	verdictPath := task.ReviewPath(projectRoot, slug, snap.CurrentReviewer, snap.ReviewerRound)
	label, prefix := reviewerName(projectRoot, slug, snap.CurrentReviewer, snap.ReviewerRound)
	who := fmt.Sprintf("%s (reviewer %s, comment IDs %s%d.N)", label, snap.CurrentReviewer, prefix, snap.ReviewerRound)
	msg := fmt.Sprintf("%s requested changes at round %d. Read %s and start the revision; cite comments by ID in your response.",
		who, snap.ReviewerRound, verdictPath)
	if snap.Phase == PhaseEscalated {
		// A fully ungraded (legacy) verdict has no grades to name.
		what := "its comments"
		if n := snap.LastCounts; n.HighMedium+n.Low+n.Question > 0 {
			what = "its high and medium comments (lows are optional; answer any questions)"
		}
		msg = fmt.Sprintf("%s requested changes at round %d, the final round: the loop is escalated to the operator. "+
			"Read %s and address %s in one fix pass, then write %s. "+
			"No re-review follows; the operator takes it from there.",
			who, snap.ReviewerRound, verdictPath, what,
			task.EngineerResponsePath(projectRoot, slug, snap.EngineerRound+1))
	}
	_, err := wakeRole(EngineerSpec(projectRoot, slug), engineerWakeMarkerStem(snap), msg)
	return err
}

// wakeReviewer nudges the persistent reviewer pane with the path of
// the latest engineer response. Only fires when the reviewer has
// already issued a verdict (ReviewerRound >= 1): the phase moving back
// to review-* then means a fresh engineer response landed and the idle
// pane must be told. Round 0 is a freshly spawned reviewer that starts
// from its role body; it is woken only to hear that the engineer gave
// up on a failing check. The wake carries the check result when the
// gate is configured.
func wakeReviewer(projectRoot, slug string, snap Snapshot) error {
	if snap.CurrentReviewer == "" {
		return nil
	}
	spec := ReviewerSpec(projectRoot, slug, snap.CurrentReviewer)
	note := checkNote(projectRoot, slug, snap)
	if snap.ReviewerRound < 1 {
		if snap.Check != task.CheckFailed {
			return nil
		}
		stem := fmt.Sprintf("check-failed-reviewer-%s-%d", snap.CurrentReviewer, snap.EngineerRound)
		_, err := wakeRole(spec, stem, strings.TrimSpace(note))
		return err
	}
	respPath := task.EngineerResponsePath(projectRoot, slug, snap.EngineerRound)
	msg := fmt.Sprintf("Engineer responded to your round %d verdict. Read %s and review round %d.%s",
		snap.ReviewerRound, respPath, snap.ReviewerRound+1, note)
	_, err := wakeRole(spec, reviewerWakeMarkerStem(snap), msg)
	return err
}

// engineerWakeMarkerStem keys the engineer wake on which verdict is
// being delivered: a new reviewer round re-arms the nudge.
func engineerWakeMarkerStem(snap Snapshot) string {
	return fmt.Sprintf("woken-%s-%d", snap.CurrentReviewer, snap.ReviewerRound)
}

// reviewerWakeMarkerStem keys the reviewer wake on which engineer
// response is being delivered: a new engineer round re-arms the nudge.
func reviewerWakeMarkerStem(snap Snapshot) string {
	return fmt.Sprintf("woken-reviewer-%s-%d", snap.CurrentReviewer, snap.EngineerRound)
}

// wakeSession delivers msg to the role pane for spec, gated by an
// idempotency marker at <roletaskdir>/state/<stem>-<created>. The
// marker name embeds the session's `#{session_created}` stamp so a
// respawn (pane crashed, then re-minted by SpawnRole on the next
// tick) clears the gate and the new pane gets nudged in turn. The
// marker is written only after sendWakeVerified confirms submission;
// on failure the next drive tick retries the whole wake.
func wakeSession(spec RoleSpawnSpec, markerStem, msg string) (wakeOutcome, error) {
	session, err := spec.SessionName()
	if err != nil {
		return wakePending, err
	}
	if !hasSession(session) {
		// Pane is not up; the spawn pass above will have failed if
		// the agent crashed. Skip the wake and let the next tick try.
		return wakeNoSession, nil
	}
	created, err := sessionCreated(session)
	if err != nil {
		// `display-message` failure means we cannot tell if this is a
		// fresh pane or the one we already nudged. Skip rather than
		// risk spamming send-keys; the next tick retries.
		return wakePending, nil
	}

	markerDir := filepath.Join(task.RoleTaskDir(spec.ProjectRoot, spec.Slug), "state")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		return wakePending, err
	}
	marker := filepath.Join(markerDir, markerStem+"-"+created)
	if _, err := os.Stat(marker); err == nil {
		return wakeDelivered, nil
	}
	delivered, err := sendWakeVerified(session, msg)
	if err != nil {
		return wakePending, err
	}
	if !delivered {
		// Pane is up but its input prompt is not (agent still booting
		// after a respawn). Nothing was sent; the next tick retries.
		return wakePending, nil
	}
	if err := os.WriteFile(marker, []byte(msg+"\n"), 0o644); err != nil {
		return wakePending, err
	}
	return wakeDelivered, nil
}

// wakeOutcome is what wakeSession achieved. wakeDelivered covers a
// wake confirmed on this call or an earlier one (marker present).
type wakeOutcome int

const (
	wakePending wakeOutcome = iota
	wakeDelivered
	wakeNoSession
)

// wakePasteSettle is how long the agent TUI gets to settle the pasted
// wake text before the Enter keypress. Sent in one send-keys call, the
// trailing Enter is swallowed as part of the paste and the message
// sits unsubmitted in the input box.
const wakePasteSettle = 500 * time.Millisecond

// wakeSubmitSettle is how long to wait after Enter before capturing
// the pane to check the input box emptied.
const wakeSubmitSettle = 500 * time.Millisecond

// sendWakeVerified delivers msg to the tmux session in split calls
// (text, settle, Enter) and confirms via capture-pane that the text
// left the input region. Returns (false, nil) without sending when
// the pane shows no input prompt yet: right after a respawn the agent
// TUI has not rendered, and text sent then lands in a launch shell or
// is lost, so the caller must leave the marker unwritten and retry
// next tick. After sending, a submission that cannot be verified
// (message still pending, or the prompt vanished) retries Enter once
// and then errors, again leaving the marker unwritten. The text goes
// with -l so one naming a key is typed, not pressed; tmux still eats a
// trailing ';' as a command separator, so free text must not end msg.
func sendWakeVerified(session, msg string) (bool, error) {
	pane, err := capturePane(session)
	if err != nil {
		// Cannot inspect the pane (likely died since hasSession).
		// Nothing sent; skip and let the next tick retry.
		return false, nil
	}
	if !hasInputPrompt(pane) {
		return false, nil
	}
	echoed := echoCount(pane, msg)
	if err := callbudget.Command("tmux", "send-keys", "-t", session, "-l", "--", msg).Run(); err != nil {
		return false, fmt.Errorf("tmux send-keys text: %w", err)
	}
	time.Sleep(wakePasteSettle)
	return submitWake(session, msg, echoed)
}

// submitTypedWake presses Enter on a msg an earlier send left in the
// input box, verified the same way. (false, nil) means nothing was
// pressed.
func submitTypedWake(session, msg string) (bool, error) {
	pane, err := capturePane(session)
	if err != nil {
		return false, nil
	}
	return submitWake(session, msg, echoCount(pane, msg))
}

// submitWake presses Enter on msg sitting in session's input box, with
// one retry. before is echoCount from ahead of the send.
func submitWake(session, msg string, before int) (bool, error) {
	for range 2 {
		if pane, err := capturePane(session); err == nil && menuBlocksEnter(pane, msg) {
			return false, fmt.Errorf("a selection menu opened in %s before enter; not pressing it", session)
		}
		if err := callbudget.Command("tmux", "send-keys", "-t", session, "Enter").Run(); err != nil {
			return false, fmt.Errorf("tmux send-keys enter: %w", err)
		}
		time.Sleep(wakeSubmitSettle)
		pane, err := capturePane(session)
		if err != nil {
			return false, fmt.Errorf("tmux capture-pane: %w", err)
		}
		if wakeSubmitted(pane, msg) || wakeLandedBeforeMenu(pane, msg, before) {
			return true, nil
		}
	}
	return false, fmt.Errorf("wake not verifiably submitted in %s after enter retry", session)
}

func capturePane(session string) (string, error) {
	out, err := callbudget.Command("tmux", "capture-pane", "-p", "-t", session).Output()
	return string(out), err
}

// wakeSubmitted reports whether the capture shows msg cleared from a
// present input region. Only the last prompt region of the capture is
// scanned: a submitted message is echoed into the transcript above
// the input line and must not count as pending. Both sides are
// reduced to alphanumerics so the prompt glyph, wrapping, and
// punctuation cannot break the match. A capture with no prompt line
// is NOT submitted: post-send it means the TUI redrew into an
// unrecognisable state, and counting that as success would silently
// lose the wake.
func wakeSubmitted(pane, msg string) bool {
	region, ok := lastInputRegion(pane)
	if !ok {
		return false
	}
	frag := wakeFrag(msg)
	if frag == "" {
		return true
	}
	return !strings.Contains(alnumOnly(region), frag)
}

func wakeFrag(msg string) string {
	frag := alnumOnly(msg)
	if len(frag) > wakePendingFragLen {
		frag = frag[:wakePendingFragLen]
	}
	return frag
}

// pastedPending reports whether the last prompt line's region holds
// msg, whatever it looks like: a pasted numbered list ("1. rebase")
// reads as a menu option to isMenuOption.
func pastedPending(pane, msg string) bool {
	lines := strings.Split(pane, "\n")
	prompt := lastPromptLine(lines)
	frag := wakeFrag(msg)
	return prompt != -1 && frag != "" && strings.Contains(alnumOnly(inputRegionAt(lines, prompt)), frag)
}

// menuBlocksEnter reports whether a selection menu, not the pasted
// msg, is on screen: Enter there would confirm an option.
func menuBlocksEnter(pane, msg string) bool {
	return menuOnScreen(pane) && !pastedPending(pane, msg)
}

// wakeLandedBeforeMenu reports a wake submitted by Enter that a menu
// then replaced (the limit menu after a fast 429, a permission
// prompt): msg left the box and the transcript above the menu echoes
// it more often than the before count taken ahead of the paste, so an
// echo of an earlier identical wake does not count. Enter went to the
// input box, since menuBlocksEnter was false just before it.
func wakeLandedBeforeMenu(pane, msg string, before int) bool {
	return menuBlocksEnter(pane, msg) && echoCount(pane, msg) > before
}

// echoCount counts msg's fragment in the transcript above the last
// prompt line.
func echoCount(pane, msg string) int {
	frag := wakeFrag(msg)
	if frag == "" {
		return 0
	}
	lines := strings.Split(pane, "\n")
	prompt := lastPromptLine(lines)
	if prompt == -1 {
		prompt = len(lines)
	}
	return strings.Count(alnumOnly(strings.Join(lines[:prompt], "\n")), frag)
}

// wakePendingFragLen bounds the message fragment matched against the
// input region, guarding against the region truncating a long message.
const wakePendingFragLen = 24

// inputPromptRune is the prompt character the claude-code TUI draws at
// the start of its input line. The TUI (>= 2.1.199) renders the input
// area as plain full-width U+2500 rules around a U+276F prompt line;
// there are no box-corner glyphs to key on.
const inputPromptRune = '❯'

// hasInputPrompt reports whether the capture contains a TUI input
// line. A selection menu (trust prompt, AskUserQuestion, the usage
// limit menu) is not one: Enter there confirms an option.
func hasInputPrompt(pane string) bool {
	_, ok := lastInputRegion(pane)
	return ok
}

// lastInputRegion returns the contents of the TUI input region: the
// LAST line whose trimmed content starts with the U+276F prompt
// character, plus any following lines up to the next full-width rule
// line or end of capture. Taking the last prompt line matters because
// submitted messages are echoed into the transcript above with the
// same glyph. Returns ok=false when no prompt line is present, or
// when that line is a selection menu's highlighted option: the menu
// replaces the input box, and the echoed prompts above it are
// transcript.
func lastInputRegion(pane string) (string, bool) {
	lines := strings.Split(pane, "\n")
	prompt := lastPromptLine(lines)
	if prompt == -1 || isMenuOption(lines, prompt) {
		return "", false
	}
	return inputRegionAt(lines, prompt), true
}

func inputRegionAt(lines []string, prompt int) string {
	var b strings.Builder
	b.WriteString(lines[prompt])
	b.WriteString("\n")
	for _, l := range lines[prompt+1:] {
		if isRuleLine(l) {
			break
		}
		b.WriteString(l)
		b.WriteString("\n")
	}
	return b.String()
}

func lastPromptLine(lines []string) int {
	prompt := -1
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), string(inputPromptRune)) {
			prompt = i
		}
	}
	return prompt
}

// menuOptionRe matches a numbered selection option ("1. Yes", "2) No").
var menuOptionRe = regexp.MustCompile(`^\d{1,2}[.)]\s+\S`)

// isMenuOption reports whether prompt line i is a selection menu's
// highlighted option: its text is numbered, or a neighbouring line is
// a numbered option. Text typed into the input box that starts with
// "1. " reads as a menu too: sendWakeVerified tells its own pasted
// text apart (pastedPending), other wakes wait until the box is empty.
func isMenuOption(lines []string, i int) bool {
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), string(inputPromptRune)))
	if menuOptionRe.MatchString(rest) {
		return true
	}
	for _, j := range []int{i - 1, i + 1} {
		if j >= 0 && j < len(lines) && menuOptionRe.MatchString(strings.TrimSpace(lines[j])) {
			return true
		}
	}
	return false
}

func menuOnScreen(pane string) bool {
	lines := strings.Split(pane, "\n")
	prompt := lastPromptLine(lines)
	return prompt != -1 && isMenuOption(lines, prompt)
}

// limitMenuWindow bounds the search, in lines above the highlighted
// option, for the menu block's start (its framing rule or its header)
// and for the banner above the block.
const limitMenuWindow = 15

// limitMenuHeader is the question Claude Code's usage-limit menu asks.
const limitMenuHeader = "what do you want to do"

// limitMenuShowing reports whether the capture ends on Claude Code's
// usage-limit menu: a selection menu whose block asks "What do you
// want to do?" and either names the limit in an option ("Stop and wait
// for limit to reset") or sits right under the limit banner. The block
// starts after the rule line framing it or, when that block does not
// match (no rule drawn, or the nearest rule belongs to the transcript),
// at the header line. Only the block and the few lines above it count,
// so a question dialog that merely mentions a limit, or a transcript
// that does, is not taken for it.
func limitMenuShowing(pane string) bool {
	lines := strings.Split(pane, "\n")
	prompt := lastPromptLine(lines)
	if prompt == -1 || !isMenuOption(lines, prompt) {
		return false
	}
	end := len(lines)
	for i := prompt + 1; i < len(lines); i++ {
		if isRuleLine(lines[i]) {
			end = i
			break
		}
	}
	floor := max(prompt-limitMenuWindow, 0)
	for i := prompt - 1; i >= floor; i-- {
		if isRuleLine(lines[i]) {
			if limitBlock(lines, i+1, end, max(i-limitMenuWindow, 0)) {
				return true
			}
			break
		}
	}
	// No rule, or a rule higher up in the transcript (the block then
	// swallows the banner): try the block from the header line.
	for i := prompt - 1; i >= floor; i-- {
		if strings.Contains(strings.ToLower(lines[i]), limitMenuHeader) {
			return limitBlock(lines, i, end, floor)
		}
	}
	return false
}

// limitBlock reports whether lines[start:end] is the limit menu block:
// it asks limitMenuHeader and either has an option naming the limit or
// sits under the limit banner (the three non-blank lines above start,
// down to floor, mention a limit and a reset).
func limitBlock(lines []string, start, end, floor int) bool {
	block := strings.ToLower(strings.Join(lines[start:end], "\n"))
	if !strings.Contains(block, limitMenuHeader) {
		return false
	}
	for _, l := range lines[start:end] {
		if menuOptionRe.MatchString(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), string(inputPromptRune)))) &&
			strings.Contains(strings.ToLower(l), "limit") {
			return true
		}
	}
	var banner []string
	for i := start - 1; i >= floor && len(banner) < 3; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" && !isRuleLine(t) {
			banner = append(banner, strings.ToLower(t))
		}
	}
	above := strings.Join(banner, "\n")
	return strings.Contains(above, "limit") && strings.Contains(above, "reset")
}

// isRuleLine reports whether the line is a full-width horizontal rule:
// non-empty after trimming and made of U+2500 only.
func isRuleLine(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" {
		return false
	}
	for _, r := range line {
		if r != '─' {
			return false
		}
	}
	return true
}

// alnumOnly strips s down to its ASCII letters and digits.
func alnumOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// writeEscalationMarker drops an idempotent marker at
// `<roletaskdir>/state/escalated-<reviewer>-<round>` so the waybar
// chip can surface the escalation. Reports whether this call created
// the marker: the first write is the once-per-transition signal the
// coordinator notification keys on. Returns (false, nil) when the
// snapshot lacks a reviewer (defensive: PhaseEscalated always carries
// one).
func writeEscalationMarker(projectRoot, slug string, snap Snapshot) (bool, error) {
	if snap.CurrentReviewer == "" || snap.ReviewerRound < 1 {
		return false, nil
	}
	markerDir := filepath.Join(task.RoleTaskDir(projectRoot, slug), "state")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		return false, err
	}
	marker := filepath.Join(markerDir, fmt.Sprintf("escalated-%s-%d", snap.CurrentReviewer, snap.ReviewerRound))
	return createMarkerExcl(marker)
}

// writeReadyMarker drops an idempotent marker at
// `<roletaskdir>/state/ready` so the waybar chip can surface
// ready-to-claim tasks once the role-loop hits PhaseDone. The marker
// is a singleton (a slug is either ready or not), cleared by
// task.Done when the operator finalises the task. Reports whether
// this call created the marker (see writeEscalationMarker).
func writeReadyMarker(projectRoot, slug string) (bool, error) {
	markerDir := filepath.Join(task.RoleTaskDir(projectRoot, slug), "state")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		return false, err
	}
	marker := filepath.Join(markerDir, "ready")
	return createMarkerExcl(marker)
}

// createMarkerExcl creates the marker file with O_EXCL so first
// creation is atomic: concurrent drives (path-watcher Reconcile plus
// the replenish hook or the role-drive CLI) cannot both observe
// "missing" and both claim the once-per-transition notify.
func createMarkerExcl(marker string) (bool, error) {
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, f.Close()
}

// notifyRoleLoop drops a tell envelope into the coordinator inbox for
// this project so the coordinator pane wakes on terminal role-loop
// transitions instead of polling. Best-effort by design: a failure
// logs to stderr and never fails the drive. Uses the explicit
// project-path variant, not NotifyCoordinatorEnv: the envelope must
// land even when the coordinator's own replenish hook drives the
// transition (the marker guard upstream already prevents repeats).
func notifyRoleLoop(projectRoot, body string) {
	project := filepath.Base(projectRoot)
	if err := hooks.NotifyCoordinatorEvent(project, "role-loop", body); err != nil {
		fmt.Fprintf(os.Stderr, "role-loop notify coordinator: %v\n", err)
	}
}

// sessionCreated returns the `#{session_created}` stamp tmux assigns
// the named session at spawn (a unix timestamp). Used by the engineer
// wake marker to detect a respawn: a fresh pane gets a different
// stamp, so the marker name changes and the next drive tick re-fires
// the send-keys nudge.
func sessionCreated(name string) (string, error) {
	out, err := callbudget.Command("tmux", "display-message", "-p", "-t", name, "#{session_created}").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
