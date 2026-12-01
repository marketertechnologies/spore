package fleet

import (
	"fmt"
	"os"
	"time"

	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/secrets"
	"github.com/versality/spore/internal/task"
)

// sandboxDecisionFresh bounds how old a decision may be and still be
// announced. The approver runs as another uid and cannot reach the
// agents' inboxes, so the tick announces decisions; one older than this
// means the tick was down and the requester has moved on.
const sandboxDecisionFresh = 24 * time.Hour

// sandboxRequestsFor is the broker lookup, replaced in tests.
var sandboxRequestsFor = secrets.SandboxRequestsIfAvailable

// noticeSandboxRequests tells the operator, the coordinator and the
// requesting task about the broker's sandbox change requests for
// projectRoot: each pending request once, each fresh decision once. It
// is a no-op without a broker.
func noticeSandboxRequests(projectRoot string, now time.Time) {
	project, err := task.ProjectName(projectRoot)
	if err != nil {
		return
	}
	reqs, ok := sandboxRequestsFor(project)
	if !ok {
		return
	}
	live := map[string]bool{}
	for _, r := range reqs {
		live[r.ID] = true
		n := hooks.SandboxNotice{
			ID: r.ID, Project: r.Project, Change: r.Describe(), Reason: r.Reason, Requester: r.Requester, Also: r.AlsoRequesters,
			Status: r.Status, DecidedBy: r.DecidedBy, DecisionReason: r.DecisionReason,
		}
		if r.ExpiresAt != nil {
			n.ExpiresAt = *r.ExpiresAt
		}
		var err error
		switch {
		case r.Status == secrets.StatusPending:
			err = hooks.NoticeSandboxRequest(projectRoot, n)
		case r.DecidedAt != nil && now.Sub(*r.DecidedAt) <= sandboxDecisionFresh:
			err = hooks.NoticeSandboxDecision(projectRoot, n)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "fleet: sandbox request %s notice: %v\n", r.ID, err)
		}
	}
	hooks.ForgetSandboxNotices(project, live)
}
