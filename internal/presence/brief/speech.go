package brief

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/versality/spore/internal/fleet"
)

// maxWords keeps the sentences under half a minute when read aloud.
const maxWords = 80

// Word caps for the names read out of slugs and project names.
const (
	taskWords    = 4
	projectWords = 3
)

// caps is how many entries each section names; 0 turns the section
// into a count.
type caps struct{ needs, finished, running, unreadable int }

// tiers is tried in order until the text fits maxWords.
var tiers = []caps{
	{3, 2, 2, 2},
	{3, 1, 2, 2},
	{3, 1, 1, 1},
	{2, 1, 1, 1},
	{2, 0, 1, 1},
	{2, 0, 0, 1},
	{1, 0, 0, 1},
}

func render(b *Brief) {
	for _, c := range tiers {
		b.Speech, b.LeftOut = say(b, c)
		if len(strings.Fields(b.Speech)) <= maxWords {
			return
		}
	}
}

func say(b *Brief, c caps) (string, LeftOut) {
	var out []string
	var left LeftOut

	var needs []string
	for _, n := range first(b.NeedsYou, c.needs) {
		needs = append(needs, capitalize(b.needSentence(n))+".")
	}
	left.NeedsYou = len(b.NeedsYou) - len(needs)
	switch {
	case len(needs) > 0:
		line := "Needs you. " + strings.Join(needs, " ")
		if left.NeedsYou > 0 {
			line += fmt.Sprintf(" And %d more.", left.NeedsYou)
		}
		if !b.AlertsKnown {
			line += " I could not read the alerts."
		}
		out = append(out, line)
	case !b.AlertsKnown:
		out = append(out, "I could not read the alerts, so a login or usage limit problem could be hiding.")
	default:
		out = append(out, "Nothing needs you.")
	}

	var projects []string
	for _, u := range b.Unreadable {
		if p := words(u.Project, projectWords); !slices.Contains(projects, p) {
			projects = append(projects, p)
		}
	}
	switch {
	case b.unknown != "":
		out = append(out, "I know of no project called "+words(b.unknown, projectWords)+".")
		return strings.Join(out, "\n"), left
	case len(projects) > 0:
		named := first(projects, c.unreadable)
		left.Unreadable = len(projects) - len(named)
		out = append(out, "I could not read all the state of "+list(named, left.Unreadable, ", ")+".")
	}

	if n := len(b.Finished); n > 0 {
		if c.finished == 0 {
			left.Finished = n
			out = append(out, count(n, "task", "tasks")+" finished.")
		} else {
			var items []string
			for _, f := range first(b.Finished, c.finished) {
				what := " is done"
				switch f.Outcome {
				case OutcomeReady:
					what = " is ready for review"
				case OutcomeClosedUnmerged:
					what = " was closed with unmerged commits"
				}
				items = append(items, b.where(f.Task, f.Project)+what)
			}
			left.Finished = n - len(items)
			out = append(out, "Finished: "+list(items, left.Finished, "; ")+".")
		}
	}

	switch n := len(b.Running); {
	case !b.SessionsKnown:
		out = append(out, "I cannot reach tmux, so I do not know what is running.")
	case n == 0 && len(b.NeedsYou) > 0:
		out = append(out, "Nothing else is running.")
	case n == 0:
		out = append(out, "Nothing is running.")
	case c.running == 0:
		left.Running = n
		if n == 1 {
			out = append(out, "1 task is running.")
		} else {
			out = append(out, fmt.Sprintf("%d tasks are running.", n))
		}
	default:
		var items []string
		for _, r := range first(b.Running, c.running) {
			items = append(items, b.where(r.Task, r.Project)+", "+stage(r))
		}
		left.Running = n - len(items)
		out = append(out, "Running: "+list(items, left.Running, "; ")+".")
	}

	switch {
	case b.projects == 0:
		out = append(out, "No project has any spore state yet.")
	case b.QuietProjects == 1:
		out = append(out, "1 project is quiet.")
	case b.QuietProjects > 1:
		out = append(out, fmt.Sprintf("%d projects are quiet.", b.QuietProjects))
	}
	return strings.Join(out, "\n"), left
}

func (b *Brief) needSentence(n Need) string {
	switch n.Kind {
	case KindLogin:
		return "the login has expired"
	case KindUsageLimit:
		s := "the usage limit is reached"
		switch {
		case n.ResetsAt == nil:
			s += ", with no reset time known"
		case n.ResetsAt.After(b.GeneratedAt):
			s += " and resets at " + spokenTime(*n.ResetsAt, b.GeneratedAt)
		default:
			s += " and was due to reset at " + spokenTime(*n.ResetsAt, b.GeneratedAt)
		}
		if n.ResumeGaveUp {
			s += ", and automatic resume gave up"
		}
		return s
	case KindEscalated:
		return "the review of " + b.where(n.Task, n.Project) + " is escalated"
	}
	switch {
	case n.Role == RoleCoordinator:
		return "the coordinator for " + words(n.Project, projectWords) + " keeps crashing"
	case strings.HasPrefix(n.Role, "reviewer"):
		return "the reviewer on " + b.where(n.Task, n.Project) + " keeps crashing"
	}
	return "the " + n.Role + " on " + b.where(n.Task, n.Project) + " keeps crashing"
}

func stage(r Run) string {
	if r.Type == TypeWorker {
		return "with a worker"
	}
	review := "first review"
	if r.Reviewer == "B" {
		review = "second review"
	}
	switch fleet.Phase(r.Phase) {
	case fleet.PhaseEngineerInitial:
		return "engineer on the first pass"
	case fleet.PhaseReviewA, fleet.PhaseReviewB:
		return fmt.Sprintf("in %s round %d", review, r.ReviewerRound)
	case fleet.PhaseEngineerReviseA, fleet.PhaseEngineerReviseB:
		return fmt.Sprintf("revising after %s round %d", review, r.ReviewerRound)
	}
	return "in a review loop"
}

func (b *Brief) where(slug, project string) string {
	name := words(withoutTicket(slug), taskWords)
	if b.scoped {
		return name
	}
	return name + " in " + words(project, projectWords)
}

// ticketKey matches a tracker key such as "hk-1254" or "mt3-9442" that
// opens or closes a slug.
var ticketKey = regexp.MustCompile(`^[a-z][a-z0-9]{1,4}-[0-9]{2,}-|-[a-z][a-z0-9]{1,4}-[0-9]{2,}$`)

// withoutTicket drops ticket keys, which are ids. A key stays when
// under two words would be left: "bump-go-126" is not a ticket.
func withoutTicket(slug string) string {
	if rest := ticketKey.ReplaceAllString(slug, ""); len(splitWords(rest)) >= 2 {
		return rest
	}
	return slug
}

// fillers are the words a shortened name must not end on.
var fillers = []string{"a", "an", "and", "at", "by", "for", "from", "in", "of", "on", "or", "per", "the", "to", "with"}

// words turns a slug into at most max speakable words.
func words(slug string, max int) string {
	f := splitWords(slug)
	if len(f) == 0 {
		return "something unnamed"
	}
	if len(f) > max {
		f = f[:max]
		for len(f) > 1 && slices.Contains(fillers, f[len(f)-1]) {
			f = f[:len(f)-1]
		}
	}
	return strings.Join(f, " ")
}

func splitWords(slug string) []string {
	return strings.FieldsFunc(slug, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func first[T any](xs []T, n int) []T {
	return xs[:min(n, len(xs))]
}

func list(items []string, more int, sep string) string {
	if more > 0 {
		return strings.Join(items, sep) + sep + fmt.Sprintf("and %d more", more)
	}
	switch {
	case len(items) != 2:
	case sep == ", ":
		return items[0] + " and " + items[1]
	default:
		return items[0] + sep + "and " + items[1]
	}
	return strings.Join(items, sep)
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// spokenTime says t the way a person would, in now's time zone.
func spokenTime(t, now time.Time) string {
	t = t.In(now.Location())
	h, m := t.Hour(), t.Minute()
	clock := fmt.Sprint((h+11)%12 + 1)
	if m != 0 {
		clock += fmt.Sprintf(":%02d", m)
	}
	switch {
	case m == 0 && h == 0:
		clock = "midnight"
	case m == 0 && h == 12:
		clock = "noon"
	case h < 5 || h >= 21:
		clock += " at night"
	case h < 12:
		clock += " in the morning"
	case h < 18:
		clock += " in the afternoon"
	default:
		clock += " in the evening"
	}
	day := func(x time.Time) time.Time {
		y, mon, d := x.Date()
		return time.Date(y, mon, d, 0, 0, 0, 0, time.UTC)
	}
	switch days := int(day(t).Sub(day(now)) / (24 * time.Hour)); {
	case days == 0:
		return clock
	case days == 1:
		return clock + " tomorrow"
	case days == -1:
		return clock + " yesterday"
	case days > 1 && days < 7:
		return clock + " on " + t.Weekday().String()
	}
	return clock + " on " + t.Format("January 2")
}
