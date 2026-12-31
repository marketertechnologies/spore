package notify

import (
	"net/http"
	"testing"

	"github.com/versality/spore/internal/events"
)

// A forced done over unmerged commits is not "finished": the brief
// says it was closed that way, and so does the alert.
func TestForcedDone(t *testing.T) {
	h := newHost(t)
	h.pass()
	forced := func(slug string) {
		h.record("grocery", events.Event{Kind: events.TaskDone, Slug: slug, Fields: map[string]string{"unmerged_discarded": "abc1234 wip"}})
	}
	forced("export")
	h.record("grocery", events.Event{Kind: events.InboxWake, Slug: "coordinator", Detail: "typed a wake line"})
	h.pass("grocery: closed with unmerged commits, export")

	// A finish still queued takes the later wording.
	h.ep.set(http.StatusInternalServerError)
	h.record("grocery", events.Event{Kind: events.RolePhase, Slug: "import", Detail: "done"})
	if err := h.run(); err == nil {
		t.Fatal("run: want a send error")
	}
	forced("import")
	h.ep.set(http.StatusOK)
	h.pass("grocery: closed with unmerged commits, import")
}
