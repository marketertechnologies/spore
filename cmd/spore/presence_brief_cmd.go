package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/versality/spore/internal/presence/brief"
	"github.com/versality/spore/internal/task"
)

const presenceBriefUsage = `spore presence brief - what is going on, short enough to be read aloud

Usage:
  spore presence brief [--project <name>] [--since 12h] [--json]

Flags:
  --project  Only this project (the main repo's basename). Login and
             usage limit are host-wide and still reported. Default: all.
  --since    Window for what finished: a Go duration (12h, 90m) or days
             (2d). Default 12h.
  --json     The same facts as structured fields, plus the sentences.

Read-only: no model call, no network. See docs/presence-brief.md.
`

func runPresenceBrief(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("presence brief", flag.ContinueOnError)
	project := fs.String("project", "", "project name")
	since := fs.String("since", "12h", "window")
	asJSON := fs.Bool("json", false, "structured output")
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, presenceBriefUsage)
		return 0
	}
	if err == nil && fs.NArg() != 0 {
		err = fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	var window time.Duration
	if err == nil {
		window, err = parseWindow(*since)
	}
	if err != nil {
		fmt.Fprintf(stderr, "spore presence brief: %v\n\n%s", err, presenceBriefUsage)
		return 2
	}

	b, err := brief.Collect(brief.Options{
		Now:      time.Now(),
		Window:   window,
		Project:  *project,
		Sessions: task.ListSessions,
		InTmux:   os.Getenv("TMUX") != "",
	})
	if err != nil {
		fmt.Fprintln(stderr, "spore presence brief:", err)
		return 1
	}
	if !*asJSON {
		fmt.Fprintln(stdout, b.Speech)
		return 0
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(b); err != nil {
		fmt.Fprintln(stderr, "spore presence brief:", err)
		return 1
	}
	return 0
}
