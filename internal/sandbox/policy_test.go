package sandbox

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const home = "/home/agent"

func TestValidateDomain(t *testing.T) {
	for _, ok := range []string{"rubygems.pkg.github.com", "npm.pkg.github.com", "*.example.org", "a-b.co.uk", "10.0.0.1", "bucket.s3.amazonaws.com", "me.github.io", "*.pkg.github.com"} {
		if err := ValidateDomain(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"*", "*.*", "*.com", "com", "localhost", "", "ex*.com", "a.*.com", "Example.com", "a..com", "-a.com", "a.com:443", "a.com/x",
		"*.co.uk", "*.com.au", "*.github.io", "*.amazonaws.com", "*.s3.amazonaws.com", "*.vercel.app", "*.cloudfront.net", "*.eu-west-1.amazonaws.com"} {
		if err := ValidateDomain(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateExcluded(t *testing.T) {
	for _, ok := range []string{"spore gh *", "spore-with-secrets *", "docker-credential-gcr get"} {
		if err := ValidateExcluded(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"bash *", "sh -c *", "/bin/zsh", "env *", "python3 *", "python3.12 x", "python *", "node *", "perl *", "ruby *", "nix *", "nix-shell *", "sudo *", "* *", "*", "", "FOO=1 x", "xargs *", "tmux *", "/usr/bin/env python3", "less *", "man *", "gcc *", "java -jar x"} {
		if err := ValidateExcluded(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateWritePath(t *testing.T) {
	for _, ok := range []string{"~/.bundle", "~/.gem", "~/.yarn", "/tmp/spore-svc-x", "~/.local/share/gem"} {
		if err := ValidateWritePath(ok, home); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"~", "/", "/home", home, "~/.claude", "~/.claude/skills", "~/.config", "~/.config/systemd/user",
		"~/.ssh", "~/.local", "~/.local/state", "~/.local/state/spore", "~/.local/state/spore/x/github.toml",
		"~/.local/share/systemd/user", "~/.bashrc", "~/.local/state/spore/services", "~/.config/spore/x", "/etc/nixos", "/var/lib/spore-secrets",
		"/var/lib", "~/x/../.ssh", "~/.cache/*", "relative/dir", "./x", home + "/.ssh/keys",
	} {
		if err := ValidateWritePath(bad, home); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateWritePathUnknownHome(t *testing.T) {
	for _, w := range []string{"/home/agent/.ssh", "/home/agent/.claude", "~/.bundle", "/tmp/x"} {
		if err := ValidateWritePath(w, ""); err == nil {
			t.Errorf("%q accepted with no home", w)
		}
	}
}

func TestImportStampsAndValidates(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	pol := &Policy{}
	req := ImportRequest{Config: Config{Enabled: true, AllowDomains: []string{"rubygems.pkg.github.com"}, AllowWrite: []string{"~/.bundle"}}}
	if err := pol.Import("marketer", req, "root", home, t0); err != nil {
		t.Fatal(err)
	}
	x := pol.Projects["marketer"].AllowDomains[0]
	if x.Value != "rubygems.pkg.github.com" || x.ApprovedBy != "root" || !x.ApprovedAt.Equal(t0) {
		t.Fatalf("extra = %+v", x)
	}
	// A re-import keeps the stamp of a value already approved.
	req.Config.AllowDomains = append(req.Config.AllowDomains, "npm.pkg.github.com")
	if err := pol.Import("marketer", req, "pilot", home, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ds := pol.Projects["marketer"].AllowDomains
	if ds[0].ApprovedBy != "root" || ds[1].ApprovedBy != "pilot" {
		t.Fatalf("stamps = %+v", ds)
	}
	for name, bad := range map[string]ImportRequest{
		"wildcard":     {Config: Config{Enabled: true, AllowDomains: []string{"*"}}},
		"shell":        {Config: Config{Enabled: true, ExcludedCommands: []string{"bash *"}}},
		"floor path":   {Config: Config{Enabled: true, AllowWrite: []string{"~/.claude"}}},
		"silent off":   {Config: Config{Enabled: false}},
		"disable mism": {Config: Config{Enabled: true}, Disable: true},
	} {
		before := len(pol.Projects["marketer"].AllowDomains)
		if err := pol.Import("marketer", bad, "root", home, t0); err == nil {
			t.Errorf("%s: import accepted", name)
		}
		if len(pol.Projects["marketer"].AllowDomains) != before {
			t.Errorf("%s: refused import changed the entry", name)
		}
	}
	if err := pol.Import("../x", req, "root", home, t0); err == nil {
		t.Error("bad project name accepted")
	}
	if err := pol.Import("legacy", ImportRequest{Config: Config{Enabled: false}, Disable: true}, "root", home, t0); err != nil {
		t.Fatal(err)
	}
	if d := pol.Projects["legacy"].Disabled; d == nil || d.ApprovedBy != "root" {
		t.Fatalf("disabled = %+v", d)
	}
}

func TestEffectiveDropsExpiredAndInvalid(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	stamp := Approval{ApprovedBy: "root", ApprovedAt: past}
	pol := &Policy{Projects: map[string]*ProjectPolicy{
		"p": {
			AllowDomains: []Extra{
				{Value: "ok.example.com", Approval: stamp},
				{Value: "*", Approval: stamp},
				{Value: "old.example.com", Approval: Approval{ApprovedBy: "root", ApprovedAt: past, ExpiresAt: &past}},
				{Value: "soon.example.com", Approval: Approval{ApprovedBy: "root", ApprovedAt: past, ExpiresAt: &future}},
			},
			AllowWrite:       []Extra{{Value: "~/.claude", Approval: stamp}},
			ExcludedCommands: []Extra{{Value: "python3 *", Approval: stamp}},
		},
		"off":     {Disabled: &stamp},
		"was-off": {Disabled: &Approval{ApprovedBy: "root", ApprovedAt: past, ExpiresAt: &past}},
	}}
	e := pol.Effective("p", home, now)
	if !e.Enabled || !reflect.DeepEqual(e.AllowDomains, []string{"ok.example.com", "soon.example.com"}) || e.AllowWrite != nil || e.ExcludedCommands != nil {
		t.Fatalf("effective = %+v", e)
	}
	if len(e.Problems) != 3 {
		t.Fatalf("problems = %q, want the wildcard, ~/.claude and python3", e.Problems)
	}
	if pol.Effective("off", home, now).Enabled {
		t.Error("disabled project rendered enabled")
	}
	if !pol.Effective("was-off", home, now).Enabled {
		t.Error("an expired disable must turn the sandbox back on")
	}
	if got := pol.Effective("absent", home, now); !reflect.DeepEqual(got, Floor()) {
		t.Errorf("absent project = %+v, want the floor", got)
	}
}

func TestPolicyRoundTripAndStrictParse(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state", PolicyFileName)
	pol, err := ReadPolicy(p)
	if err != nil || len(pol.Projects) != 0 {
		t.Fatalf("missing file: %+v %v", pol, err)
	}
	if err := pol.Import("crm", ImportRequest{Config: Config{Enabled: true, AllowDomains: []string{"rubygems.pkg.github.com"}}}, "root", home, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := WritePolicy(p, pol); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(p)); len(ents) != 1 {
		t.Fatalf("temp file left behind: %v", ents)
	}
	back, err := ReadPolicy(p)
	if err != nil || back.Projects["crm"].AllowDomains[0].Value != "rubygems.pkg.github.com" {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	for name, body := range map[string]string{
		"version":     `{"version":2,"projects":{}}`,
		"unknown key": `{"version":1,"projects":{"a":{"allow_all":true}}}`,
		"null entry":  `{"version":1,"projects":{"a":null}}`,
		"not json":    `{`,
	} {
		if _, err := ParsePolicy([]byte(body)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestRecheck(t *testing.T) {
	e := Effective{Enabled: true, AllowDomains: []string{"*", "a.example.com"}, ExcludedCommands: []string{"bash *"}, AllowWrite: []string{"~/.ssh"}}.Recheck(home)
	if !reflect.DeepEqual(e.AllowDomains, []string{"a.example.com"}) || e.ExcludedCommands != nil || e.AllowWrite != nil || len(e.Problems) != 3 {
		t.Fatalf("recheck = %+v", e)
	}
}

func TestDifferences(t *testing.T) {
	if d := Differences(Config{Enabled: true, AllowDomains: []string{"b.x.y", "a.x.y"}}, Effective{Enabled: true, AllowDomains: []string{"a.x.y", "b.x.y"}}); d != nil {
		t.Errorf("order-only change reported: %q", d)
	}
	d := Differences(Config{Enabled: false, ExcludedCommands: []string{"bash *"}}, Floor())
	if len(d) != 2 || !strings.Contains(d[0], "enabled") || !strings.Contains(d[1], "bash *") {
		t.Errorf("differences = %q", d)
	}
}
