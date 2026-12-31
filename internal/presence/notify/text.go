package notify

import (
	"regexp"
	"strings"
	"time"

	"github.com/versality/spore/internal/events"
	"github.com/versality/spore/internal/hooks"
)

// A message is a fixed template plus a project, a slug or a parsed
// time, and nothing else: it leaves the host.

const maxName = 48

var (
	unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	// pathOrMail marks a value that is no name at all: rewriting its
	// separators would still send the path or address.
	pathOrMail = regexp.MustCompile(`[/\\@]`)
)

// clean bounds and scrubs a project or slug, which a ledger line can
// set to anything.
func clean(name string) string {
	if pathOrMail.MatchString(name) {
		return "unknown"
	}
	s := unsafeName.ReplaceAllString(events.Scrub(name, 200), "-")
	if len(s) > maxName {
		s = s[:maxName]
	}
	if s = strings.Trim(s, "-."); s == "" {
		return "unknown"
	}
	return s
}

const (
	textTest      = "spore: test message"
	textLoggedOut = "spore: logged out of Claude, run /login"
)

// Templates of the ledger messages, the ones queued in the record.
const (
	tmplFinished         = "finished"
	tmplClosedUnmerged   = "closed-unmerged"
	tmplEscalated        = "escalated"
	tmplCrashLoop        = "crash-loop"
	tmplCoordinatorCrash = "coordinator-crash"
)

var templates = map[string]struct {
	kind string
	text func(project, slug string) string
}{
	tmplFinished:         {KindFinished, textFinished},
	tmplClosedUnmerged:   {KindFinished, textClosedUnmerged},
	tmplEscalated:        {KindNeedsYou, textEscalated},
	tmplCrashLoop:        {KindNeedsYou, textCrashLoop},
	tmplCoordinatorCrash: {KindNeedsYou, func(project, _ string) string { return textCoordinatorCrash(project) }},
}

// render sets Kind and Text from the template, false when m names none.
func (m *message) render() bool {
	t, ok := templates[m.Tmpl]
	if ok {
		m.Kind, m.Text = t.kind, t.text(m.Project, m.Slug)
	}
	return ok
}

func textLoginExpiry(at time.Time) string {
	return "spore: Claude login ends " + hooks.FormatResumeTime(at) + ", run /login"
}

func textUsageLimit(reset time.Time) string {
	if reset.IsZero() {
		return "spore: usage limit reached"
	}
	return "spore: usage limit reached, resets " + hooks.FormatResumeTime(reset)
}

func textFinished(project, slug string) string {
	return clean(project) + ": finished, " + clean(slug)
}

func textClosedUnmerged(project, slug string) string {
	return clean(project) + ": closed with unmerged commits, " + clean(slug)
}

func textEscalated(project, slug string) string {
	return clean(project) + ": needs you, " + clean(slug) + " escalated"
}

func textCrashLoop(project, slug string) string {
	return clean(project) + ": needs you, " + clean(slug) + " keeps crashing"
}

func textCoordinatorCrash(project string) string {
	return clean(project) + ": needs you, coordinator keeps crashing"
}
