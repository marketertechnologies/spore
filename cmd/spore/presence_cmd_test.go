package main

import (
	"slices"
	"strings"
	"testing"
)

func TestPresenceCommandTable(t *testing.T) {
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, t.TempDir())
	}
	want := []string{"brief", "notify", "reply", "serve"}
	var names []string
	for _, c := range presenceCommands {
		names = append(names, c.name)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("subcommands %q, want %q", names, want)
	}

	run := func(args ...string) (int, string, string) {
		return captureFn(t, func() int { return runPresence(args) })
	}
	code, usage, _ := run("help")
	if code != 0 {
		t.Errorf("help: exit %d", code)
	}
	for _, c := range presenceCommands {
		if !strings.Contains(usage, "  "+c.name+" ") || !strings.Contains(usage, c.summary) {
			t.Errorf("usage does not list %s:\n%s", c.name, usage)
		}
		// Each subcommand's own help proves the name reached it.
		code, out, errOut := run(c.name, "--help")
		if code != 0 || !strings.Contains(out+errOut, "spore presence "+c.name+" - ") {
			t.Errorf("%s --help: exit %d\n%s%s", c.name, code, out, errOut)
		}
	}
	for _, flag := range []string{"-h", "--help"} {
		if code, out, _ := run(flag); code != 0 || out != usage {
			t.Errorf("%s: exit %d %q", flag, code, out)
		}
	}
	if code, out, errOut := run(); code != 2 || out != "" || errOut != usage {
		t.Errorf("no subcommand: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	code, out, errOut := run("nope")
	if code != 2 || out != "" || !strings.Contains(errOut, `unknown subcommand "nope"`) || !strings.HasSuffix(errOut, usage) {
		t.Errorf("unknown subcommand: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}
