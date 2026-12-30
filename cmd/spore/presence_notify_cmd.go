package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/versality/spore/internal/presence/notify"
)

const presenceNotifyUsage = `spore presence notify - text the operator's phone through ntfy

Usage:
  spore presence notify [--dry-run | --test]

One pass: read the alert claims, the login state and the events
ledgers, send what is new, exit. Settings live in
~/.config/spore/presence/notify.toml (mode 0600); without that file it
does nothing. See docs/alerts.md.

Flags:
  --dry-run   Print what would be sent; send and record nothing.
  --test      Send one fixed test message.
`

func runPresenceNotify(args []string) int {
	fs := flag.NewFlagSet("presence notify", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, presenceNotifyUsage) }
	dryRun := fs.Bool("dry-run", false, "")
	test := fs.Bool("test", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 || (*dryRun && *test) {
		fmt.Fprint(os.Stderr, presenceNotifyUsage)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "spore presence notify:", err)
		return 1
	}

	cfg, err := notify.LoadConfig()
	if errors.Is(err, notify.ErrNotConfigured) {
		if *dryRun || *test {
			fmt.Println("phone alerts are not configured; nothing sent")
		}
		return 0
	}
	if err != nil {
		return fail(err)
	}
	if *test {
		if err := notify.SendTest(cfg); err != nil {
			return fail(err)
		}
		fmt.Println("test message sent")
		return 0
	}
	if err := notify.Run(cfg, notify.Options{DryRun: *dryRun, Out: os.Stdout}); err != nil {
		return fail(err)
	}
	return 0
}
