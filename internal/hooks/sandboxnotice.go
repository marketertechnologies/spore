package hooks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/task"
)

// SandboxNotice is one sandbox change request (Status "pending") or
// its decision ("approved", "denied"), as told to the people who care.
// Reason and Requester are agent-supplied text.
type SandboxNotice struct {
	ID        string
	Project   string
	Change    string
	Reason    string
	Requester string
	// Also are further tasks that asked for the same change.
	Also      []string
	Status    string
	DecidedBy string
	// DecisionReason is the approver's reason for a denial.
	DecisionReason string
	// ExpiresAt is zero when an approval has no end.
	ExpiresAt time.Time
}

const (
	// SandboxRequestSource is the coordinator inbox source of a new
	// request.
	SandboxRequestSource = "sandbox-request"
	// SandboxDecisionSource is the source of a decision notice.
	SandboxDecisionSource = "sandbox-decision"
)

func sandboxClaim(kind string, n SandboxNotice) string {
	return filepath.Join(AlertsDir(), kind+"@"+n.Project+"."+n.ID)
}

func clip(s string, n int) string {
	s = oneLine(strings.TrimSpace(s))
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// NoticeSandboxRequest tells the operator (every attached tmux client)
// and project's coordinator about a pending request, and records it in
// events.jsonl. Each request is announced once: the claim is an O_EXCL
// file, so the requesting command and the fleet tick cannot double up.
func NoticeSandboxRequest(projectRoot string, n SandboxNotice) error {
	dir := AlertsDir()
	if dir == "" {
		return errors.New("alerts: no state dir")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	claim := sandboxClaim("sandbox-request", n)
	ok, err := claimAlert(claim, alertNow().Format(time.RFC3339)+" "+n.Change)
	if err != nil || !ok {
		return err
	}
	by := n.Requester
	if by == "" {
		by = "an agent"
	}
	reason := clip(n.Reason, 200)
	var errs []error
	errs = append(errs, displayToOperator(fmt.Sprintf(
		"spore: [%s] sandbox request %s from %s: %s (%s). Approve: sudo spore sandbox approve %s",
		n.Project, n.ID, by, n.Change, clip(n.Reason, 80), n.ID)))
	errs = append(errs, NotifyCoordinatorEvent(n.Project, SandboxRequestSource, fmt.Sprintf(
		"Sandbox change request %s from %s: %s. Reason: %s. Approving or denying is the operator's alone "+
			"(root or the sandbox approver group; you cannot): tell the operator it is waiting "+
			"(`spore sandbox requests` lists it, `sudo spore sandbox approve %s` approves). "+
			"The requester is told when it is decided.", n.ID, by, n.Change, reason, n.ID)))
	if err := errors.Join(errs...); err != nil {
		// Release the claim so the next pass tells them again.
		_ = os.Remove(claim)
		return err
	}
	task.RecordEvent(projectRoot, events.Event{
		Kind: events.SandboxRequest, Slug: n.Requester, Detail: n.Change,
		Fields: map[string]string{"id": n.ID},
	})
	return nil
}

// NoticeSandboxDecision tells the requester's inbox and the
// coordinator that a request was approved or denied, once per
// request, and records it in events.jsonl.
func NoticeSandboxDecision(projectRoot string, n SandboxNotice) error {
	dir := AlertsDir()
	if dir == "" {
		return errors.New("alerts: no state dir")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	claim := sandboxClaim("sandbox-decision", n)
	ok, err := claimAlert(claim, alertNow().Format(time.RFC3339)+" "+n.Status)
	if err != nil || !ok {
		return err
	}
	msg := fmt.Sprintf("Sandbox request %s (%s) was %s by %s", n.ID, n.Change, n.Status, n.DecidedBy)
	switch {
	case n.Status == "expired":
		msg = fmt.Sprintf("Sandbox request %s (%s) expired undecided; ask again if you still need it.", n.ID, n.Change)
	case n.Status == "approved" && n.ExpiresAt.IsZero():
		msg += ". It applies from the next pane launch (a worker or role loop must be respawned to pick it up)."
	case n.Status == "approved":
		msg += fmt.Sprintf(" until %s. It applies from the next pane launch (a worker or role loop must be respawned to pick it up).", n.ExpiresAt.UTC().Format(time.RFC3339))
	case n.DecisionReason != "":
		msg += ": " + clip(n.DecisionReason, 200)
	default:
		msg += "."
	}
	var errs []error
	errs = append(errs, NotifyCoordinatorEvent(n.Project, SandboxDecisionSource, msg))
	for _, slug := range append([]string{n.Requester}, n.Also...) {
		if slug != "" && slug != "coordinator" {
			errs = append(errs, tellTaskIfLive(projectRoot, slug, msg))
		}
	}
	if err := errors.Join(errs...); err != nil {
		_ = os.Remove(claim)
		return err
	}
	fields := map[string]string{"id": n.ID, "status": n.Status, "by": n.DecidedBy}
	task.RecordEvent(projectRoot, events.Event{Kind: events.SandboxDecision, Slug: n.Requester, Detail: n.Change, Fields: fields})
	return nil
}

// tellTaskIfLive writes msg to slug's inbox when that task has a state
// dir; a finished or unknown task is not resurrected.
func tellTaskIfLive(projectRoot, slug, msg string) error {
	if !plainSlug(slug) {
		return nil
	}
	state, err := task.StateDirForProject(projectRoot)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(filepath.Join(state, slug)); err != nil || !fi.IsDir() {
		return nil
	}
	inbox, err := task.InboxDirForProject(projectRoot, slug)
	if err != nil {
		return err
	}
	return task.TellDir(inbox, slug, msg)
}

// ForgetSandboxNotices drops project's claim files for requests the
// broker no longer lists (live holds the ids it still does).
func ForgetSandboxNotices(project string, live map[string]bool) {
	dir := AlertsDir()
	if dir == "" {
		return
	}
	for _, kind := range []string{"sandbox-request", "sandbox-decision"} {
		prefix := kind + "@" + project + "."
		matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*"))
		for _, m := range matches {
			if id := strings.TrimPrefix(filepath.Base(m), prefix); !live[id] {
				_ = os.Remove(m)
			}
		}
	}
}

// plainSlug reports whether slug is one path segment: the broker
// already filters labels, but a slug becomes a path here.
func plainSlug(slug string) bool {
	return slug != "" && slug != "." && slug != ".." && !strings.ContainsAny(slug, `/\`) && !strings.ContainsRune(slug, 0)
}
