package sandbox

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestValidateChange(t *testing.T) {
	const home = "/home/agent"
	ok := []struct{ kind, value string }{
		{KindAllowDomain, "rubygems.pkg.github.com"},
		{KindAllowWrite, "/var/cache/gems"},
		{KindAllowWrite, "~/.cache/gems"},
		{KindExcludeCommand, "spore-with-secrets *"},
		{KindDisableSandbox, ""},
	}
	for _, c := range ok {
		if err := ValidateChange(c.kind, c.value, home); err != nil {
			t.Errorf("%s %q refused: %v", c.kind, c.value, err)
		}
	}
	bad := []struct{ kind, value, want string }{
		{KindAllowDomain, "*", "wildcard"},
		{KindAllowDomain, "*.example.com", "wildcard"},
		{KindAllowDomain, "com", "single label"},
		{KindAllowDomain, "Example.com", "lower case"},
		{KindAllowDomain, "a.example.com\nb.example.com", "non-printable"},
		{KindAllowDomain, " example.com", "space"},
		{KindAllowWrite, "~/.ssh", "protected"},
		{KindAllowWrite, "~/.config/spore/x", "protected"},
		{KindAllowWrite, "/etc", "protected"},
		{KindAllowWrite, "/tmp/*", "glob"},
		{KindAllowWrite, "/tmp/../etc", ".."},
		{KindExcludeCommand, "bash -c *", "bash"},
		{KindExcludeCommand, "python3 x", "python3"},
		{KindExcludeCommand, "FOO=1 tool", "env assignment"},
		{KindExcludeCommand, "*", "wildcard"},
		{KindDisableSandbox, "now", "no value"},
		{"allow-everything", "x", "unknown change kind"},
		{KindAllowDomain, strings.Repeat("a", 600) + ".com", "over"},
	}
	for _, c := range bad {
		err := ValidateChange(c.kind, c.value, home)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %q: err = %v, want %q", c.kind, c.value, err, c.want)
		}
	}
}

func TestApplyStampsAndReplaces(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	exp := now.Add(7 * 24 * time.Hour)
	pol := &Policy{}
	ap := Approval{ApprovedBy: "alice", ApprovedAt: now, ExpiresAt: &exp}
	if _, err := pol.Apply("alpha", KindAllowDomain, "pkg.example.com", ap, "/home/a", now); err != nil {
		t.Fatal(err)
	}
	x := pol.Projects["alpha"].AllowDomains
	if len(x) != 1 || x[0].ApprovedBy != "alice" || !x[0].ExpiresAt.Equal(exp) {
		t.Fatalf("stored = %+v", x)
	}
	later := now.Add(time.Hour)
	ap2 := Approval{ApprovedBy: "bob", ApprovedAt: later}
	if _, err := pol.Apply("alpha", KindAllowDomain, "pkg.example.com", ap2, "/home/a", later); err != nil {
		t.Fatal(err)
	}
	x = pol.Projects["alpha"].AllowDomains
	if len(x) != 1 || x[0].ApprovedBy != "bob" || x[0].ExpiresAt != nil {
		t.Fatalf("replace = %+v", x)
	}
	if _, err := pol.Apply("alpha", KindAllowWrite, "~/.ssh", ap, "/home/a", now); err == nil {
		t.Fatal("protected path applied")
	}
	if _, err := pol.Apply("../x", KindAllowDomain, "a.example.com", ap, "/home/a", now); err == nil {
		t.Fatal("bad project name applied")
	}
	if _, err := pol.Apply("alpha", KindDisableSandbox, "", ap, "/home/a", now); err != nil {
		t.Fatal(err)
	}
	if e := pol.Effective("alpha", "/home/a", now); e.Enabled || !reflect.DeepEqual(e.AllowDomains, []string{"pkg.example.com"}) {
		t.Fatalf("effective = %+v", e)
	}
	// An expired entry drops at render and is pruned by the next apply.
	if e := pol.Effective("alpha", "/home/a", exp.Add(24*time.Hour)); !e.Enabled && pol.Projects["alpha"].Disabled.ExpiresAt != nil {
		t.Fatalf("expired disable still holds: %+v", e)
	}
	old := &Policy{Projects: map[string]*ProjectPolicy{"alpha": {AllowDomains: []Extra{{Value: "old.example.com", Approval: Approval{ExpiresAt: &now}}}}}}
	if _, err := old.Apply("alpha", KindAllowDomain, "new.example.com", ap2, "/home/a", later); err != nil {
		t.Fatal(err)
	}
	if got := old.Projects["alpha"].AllowDomains; len(got) != 1 || got[0].Value != "new.example.com" {
		t.Fatalf("expired entry not pruned: %+v", got)
	}
}

func TestApplyKeepsLongerApproval(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	hour := now.Add(time.Hour)
	week := now.Add(7 * 24 * time.Hour)
	perm := Approval{ApprovedBy: "alice", ApprovedAt: now}
	short := Approval{ApprovedBy: "bob", ApprovedAt: now.Add(time.Minute), ExpiresAt: &hour}
	long := Approval{ApprovedBy: "carol", ApprovedAt: now.Add(2 * time.Minute), ExpiresAt: &week}
	pol := &Policy{}
	apply := func(kind, v string, ap Approval) Approval {
		t.Helper()
		got, err := pol.Apply("alpha", kind, v, ap, "/home/a", now)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	apply(KindAllowDomain, "a.example.com", perm)
	if got := apply(KindAllowDomain, "a.example.com", short); got.ApprovedBy != "alice" {
		t.Fatalf("1h approval shortened a permanent one: %+v", got)
	}
	if x := pol.Projects["alpha"].AllowDomains; len(x) != 1 || x[0].ApprovedBy != "alice" || x[0].ExpiresAt != nil {
		t.Fatalf("stored = %+v", x)
	}
	apply(KindAllowWrite, "/var/cache/gems", short)
	if got := apply(KindAllowWrite, "/var/cache/gems", long); got.ApprovedBy != "carol" {
		t.Fatalf("longer approval not taken: %+v", got)
	}
	if got := apply(KindAllowWrite, "/var/cache/gems", perm); got.ApprovedBy != "alice" || got.ExpiresAt != nil {
		t.Fatalf("permanent approval not taken: %+v", got)
	}
	apply(KindDisableSandbox, "", long)
	if got := apply(KindDisableSandbox, "", short); got.ApprovedBy != "carol" {
		t.Fatalf("disable shortened: %+v", got)
	}
	if d := pol.Projects["alpha"].Disabled; d.ApprovedBy != "carol" {
		t.Fatalf("disabled = %+v", d)
	}
}

func TestParseSpan(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"90m": 90 * time.Minute, "12h": 12 * time.Hour, "7d": 7 * 24 * time.Hour, "2w": 14 * 24 * time.Hour, "0.5d": 12 * time.Hour,
	} {
		if got, err := ParseSpan(in); err != nil || got != want {
			t.Errorf("ParseSpan(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "-1d", "d", "abc", "0d", "999d", "99999w", "1e9d"} {
		if _, err := ParseSpan(in); err == nil {
			t.Errorf("ParseSpan(%q) accepted", in)
		}
	}
}
