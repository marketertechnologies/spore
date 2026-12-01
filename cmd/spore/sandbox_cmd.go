package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/versality/spore/internal/sandbox"
	"github.com/versality/spore/internal/secrets"
)

const sandboxUsage = `spore sandbox - Claude Code sandbox settings for spore panes

Usage:
  spore sandbox settings [--project DIR] [--coordinator]
  spore sandbox pane-settings [--project DIR] [--coordinator]
  spore sandbox import --project DIR [--disable]
  spore sandbox prepare [DIR]

Subcommands:
  settings  Print the --settings JSON spore passes to the project's panes
            (via $SPORE_SANDBOX_SETTINGS): sandbox.enabled plus the
            project's extras from the host sandbox policy. Prints
            nothing when the policy turns the sandbox off. Problems
            (dropped values, a spore.toml [sandbox] that differs from
            the policy) go to stderr. The host-wide floor is in the
            managed drop-in (spore hooks settings --managed).
  pane-settings
            What a pane launches with: like settings, but it exits 1
            when DIR has no spore.toml, and it prepares DIR's checkout
            like prepare.
            Coordinator launches run it (with --coordinator) at exec
            time so a respawn picks up policy changes.
            Without --coordinator the JSON also masks the tmux socket
            directory and the other host control sockets (docker,
            podman, the systemd user bus) that exist now: worker and
            role panes must not reach the tmux server. --coordinator
            keeps them reachable.
  import    Copy DIR's spore.toml [sandbox] section into the host
            policy, held by the secrets broker. Root or the pilot group
            only (sudo spore sandbox import ...). Every value is
            validated; a wildcard domain, a shell or interpreter in
            excluded_commands or a protected allow_write path refuses
            the whole import. enabled = false needs --disable.
  prepare   Add the sandbox placeholder names to the checkout's
            info/exclude and create an empty .gitmodules when missing
            (default DIR: the current directory). Spawns do this already.

spore.toml [sandbox] is advisory: panes render from the host policy
only, so an agent editing spore.toml changes nothing until an operator
imports it. See docs/sandbox.md.
`

func paneKind(coordinator bool) sandbox.PaneKind {
	if coordinator {
		return sandbox.CoordinatorPane
	}
	return sandbox.WorkerPane
}

func runSandbox(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, sandboxUsage)
		return 2
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Print(sandboxUsage)
		return 0
	case "settings":
		fs := flag.NewFlagSet("sandbox settings", flag.ContinueOnError)
		project := fs.String("project", ".", "project root holding spore.toml")
		coordinator := fs.Bool("coordinator", false, "render for a coordinator pane (tmux socket stays reachable)")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		js, err := sandbox.PaneJSON(*project, paneKind(*coordinator))
		if err != nil {
			fmt.Fprintf(os.Stderr, "spore sandbox: %s: %v\n", *project, err)
		}
		if js != "" {
			fmt.Println(js)
		}
		return 0
	case "pane-settings":
		fs := flag.NewFlagSet("sandbox pane-settings", flag.ContinueOnError)
		project := fs.String("project", ".", "project root holding spore.toml")
		coordinator := fs.Bool("coordinator", false, "render for a coordinator pane (tmux socket stays reachable)")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if _, err := os.Stat(filepath.Join(*project, "spore.toml")); err != nil {
			fmt.Fprintf(os.Stderr, "spore sandbox: %v\n", err)
			return 1
		}
		js, err := sandbox.PaneJSON(*project, paneKind(*coordinator))
		if err != nil {
			fmt.Fprintf(os.Stderr, "spore sandbox: %s: %v\n", *project, err)
		}
		if js != "" {
			if err := sandbox.PrepareCheckout(*project); err != nil {
				fmt.Fprintf(os.Stderr, "spore sandbox: %v\n", err)
			}
			fmt.Println(js)
		}
		return 0
	case "import":
		return runSandboxImport(args[1:])
	case "prepare":
		dir := "."
		if len(args) > 2 {
			fmt.Fprint(os.Stderr, sandboxUsage)
			return 2
		}
		if len(args) == 2 {
			dir = args[1]
		}
		if err := sandbox.PrepareCheckout(dir); err != nil {
			fmt.Fprintf(os.Stderr, "spore sandbox: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(os.Stderr, "spore sandbox: unknown subcommand %q\n\n%s", args[0], sandboxUsage)
		return 2
	}
}

func runSandboxImport(args []string) int {
	fs := flag.NewFlagSet("sandbox import", flag.ContinueOnError)
	project := fs.String("project", "", "project root whose spore.toml [sandbox] to import")
	disable := fs.Bool("disable", false, "approve enabled = false (the project's panes run unsandboxed)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *project == "" || fs.NArg() > 0 {
		fmt.Fprint(os.Stderr, sandboxUsage)
		return 2
	}
	c, err := sandbox.Load(*project)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore sandbox import: %v\n", err)
		return 1
	}
	name, err := sandbox.ProjectName(*project)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore sandbox import: %v\n", err)
		return 1
	}
	if !secrets.Available() {
		fmt.Fprintf(os.Stderr, "spore sandbox import: %v (the host sandbox policy lives in the broker)\n", secrets.ErrUnavailable)
		return 1
	}
	out, e, err := secrets.SandboxImport(name, sandbox.ImportRequest{Config: c, Disable: *disable})
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore sandbox import: %v\n", err)
		return 1
	}
	fmt.Print(out)
	b, _ := json.Marshal(e)
	fmt.Println(string(b))
	return 0
}
