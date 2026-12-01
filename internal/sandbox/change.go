package sandbox

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Change kinds an agent may ask for and an approver may grant.
const (
	KindAllowDomain    = "allow-domain"
	KindAllowWrite     = "allow-write"
	KindExcludeCommand = "exclude-command"
	KindDisableSandbox = "disable-sandbox"
)

// Kinds lists every change kind.
var Kinds = []string{KindAllowDomain, KindAllowWrite, KindExcludeCommand, KindDisableSandbox}

// MaxApprovalSpan caps an approval's --for.
const MaxApprovalSpan = 365 * 24 * time.Hour

const maxValueLen = 512

// ValidateChange refuses a change the policy would never hold. Agent
// requests are stricter than a spore.toml import: a domain must be an
// exact host (wildcards go through `sudo spore sandbox import`). The
// value is shown to the operator, so control characters are refused.
func ValidateChange(kind, value, home string) error {
	if len(value) > maxValueLen {
		return fmt.Errorf("value over %d bytes", maxValueLen)
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return errors.New("value has a control or non-printable character")
		}
	}
	if value != strings.TrimSpace(value) {
		return errors.New("value has leading or trailing space")
	}
	switch kind {
	case KindAllowDomain:
		if strings.Contains(value, "*") {
			return errors.New("wildcard domain: request an exact host (wildcards go through `sudo spore sandbox import`)")
		}
		return ValidateDomain(value)
	case KindAllowWrite:
		return ValidateWritePath(value, home)
	case KindExcludeCommand:
		return ValidateExcluded(value)
	case KindDisableSandbox:
		if value != "" {
			return errors.New("disable-sandbox takes no value")
		}
		return nil
	}
	return fmt.Errorf("unknown change kind %q (want one of %s)", kind, strings.Join(Kinds, ", "))
}

// longer reports whether a outlasts b (no expiry outlasts any).
func longer(a, b Approval) bool {
	switch {
	case b.ExpiresAt == nil:
		return false
	case a.ExpiresAt == nil:
		return true
	}
	return a.ExpiresAt.After(*b.ExpiresAt)
}

// Apply adds one approved change to project's entry, stamped with ap,
// after validating it again against home, and returns the approval now
// in force. A value already present keeps whichever approval lasts
// longer, so approving a duplicate never shortens an existing approval;
// expired entries are dropped.
func (pol *Policy) Apply(project, kind, value string, ap Approval, home string, now time.Time) (Approval, error) {
	if !ValidProjectName(project) {
		return Approval{}, fmt.Errorf("sandbox policy: bad project name %q", project)
	}
	if err := ValidateChange(kind, value, home); err != nil {
		return Approval{}, fmt.Errorf("sandbox policy: refused: %w", err)
	}
	if pol.Projects == nil {
		pol.Projects = map[string]*ProjectPolicy{}
	}
	pp := pol.Projects[project]
	if pp == nil {
		pp = &ProjectPolicy{}
		pol.Projects[project] = pp
	}
	pp.AllowDomains = live(pp.AllowDomains, now)
	pp.AllowWrite = live(pp.AllowWrite, now)
	pp.ExcludedCommands = live(pp.ExcludedCommands, now)
	if pp.Disabled != nil && pp.Disabled.expired(now) {
		pp.Disabled = nil
	}
	inForce := ap
	put := func(xs []Extra) []Extra {
		out := make([]Extra, 0, len(xs)+1)
		for _, x := range xs {
			if x.Value != value {
				out = append(out, x)
			} else if longer(x.Approval, ap) {
				inForce = x.Approval
				return xs
			}
		}
		return append(out, Extra{Value: value, Approval: ap})
	}
	switch kind {
	case KindAllowDomain:
		pp.AllowDomains = put(pp.AllowDomains)
	case KindAllowWrite:
		pp.AllowWrite = put(pp.AllowWrite)
	case KindExcludeCommand:
		pp.ExcludedCommands = put(pp.ExcludedCommands)
	case KindDisableSandbox:
		if pp.Disabled != nil && longer(*pp.Disabled, ap) {
			inForce = *pp.Disabled
		} else {
			a := ap
			pp.Disabled = &a
		}
	}
	return inForce, nil
}

func live(xs []Extra, now time.Time) []Extra {
	var out []Extra
	for _, x := range xs {
		if !x.expired(now) {
			out = append(out, x)
		}
	}
	return out
}

// ParseSpan reads an approval length: a Go duration, or a number of
// days ("7d") or weeks ("2w"). It must be positive and at most
// MaxApprovalSpan.
func ParseSpan(s string) (time.Duration, error) {
	var d time.Duration
	switch {
	case strings.HasSuffix(s, "d"), strings.HasSuffix(s, "w"):
		n, err := strconv.ParseFloat(s[:len(s)-1], 64)
		if err != nil || math.IsNaN(n) {
			return 0, fmt.Errorf("duration %q: want e.g. 12h, 7d or 2w", s)
		}
		unit := 24 * time.Hour
		if s[len(s)-1] == 'w' {
			unit *= 7
		}
		if n > float64(MaxApprovalSpan/unit)+1 {
			return 0, fmt.Errorf("duration %q: over the %s cap", s, MaxApprovalSpan)
		}
		d = time.Duration(n * float64(unit))
	default:
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("duration %q: want e.g. 12h, 7d or 2w", s)
		}
	}
	if d <= 0 || d > MaxApprovalSpan {
		return 0, fmt.Errorf("duration %q: want more than 0 and at most %s", s, MaxApprovalSpan)
	}
	return d, nil
}
