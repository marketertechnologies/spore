package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/versality/spore/internal/presence/talk"
	"github.com/versality/spore/internal/task"
)

const presenceServeUsage = `spore presence serve - push-to-talk page for the coordinators on this host

Usage:
  spore presence serve [--init]

Off unless ~/.config/spore/presence/talk.toml says enabled = true. It
listens on loopback only. See docs/presence-talk.md.

Flags:
  --init   Write the settings file, enabled, with a new random token.
`

func runPresenceServe(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return presenceServe(ctx, args, os.Stdout, os.Stderr)
}

func presenceServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("presence serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, presenceServeUsage) }
	initFlag := fs.Bool("init", false, "")
	switch err := fs.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	case fs.NArg() != 0:
		fmt.Fprint(stderr, presenceServeUsage)
		return 2
	}
	failed := func(err error) int {
		fmt.Fprintln(stderr, "spore presence serve:", err)
		return 1
	}
	path, err := talk.SettingsPath()
	if err != nil {
		return failed(err)
	}
	if *initFlag {
		if err := talk.InitSettings(path); err != nil {
			return failed(err)
		}
		fmt.Fprintf(stdout, "wrote %s\nThe token in it is the page's login. Start the page with: spore presence serve\n", path)
		return 0
	}
	cfg, err := talk.LoadSettings(path)
	if errors.Is(err, talk.ErrNotConfigured) || (err == nil && !cfg.Enabled) {
		fmt.Fprintf(stdout, "spore presence talk is off.\nTo enable it run: spore presence serve --init\nor set enabled = true in %s\n", path)
		return 0
	}
	if err != nil {
		return failed(err)
	}
	store, err := talk.DefaultStore()
	if err != nil {
		return failed(err)
	}
	coordinators, err := task.CoordinatorStateDir()
	if err != nil {
		return failed(err)
	}
	server, err := talk.NewServer(cfg, store, coordinators)
	if err != nil {
		return failed(err)
	}
	ln, err := talk.Listen(cfg.Listen)
	if err != nil {
		return failed(err)
	}
	fmt.Fprintf(stdout, "spore presence talk: http://%s/\nLog in with the token in %s. Ctrl-C stops it.\n", ln.Addr(), path)
	if err := server.Serve(ctx, ln); err != nil {
		return failed(err)
	}
	return 0
}
