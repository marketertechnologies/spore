package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/sandbox"
	"github.com/versality/spore/internal/secrets"
	"github.com/versality/spore/internal/task"
)

const sandboxUsage = `spore sandbox - Claude Code sandbox settings for spore panes

Usage:
  spore sandbox settings [--project DIR]
  spore sandbox pane-settings [--project DIR]
  spore sandbox import --project DIR [--disable]
  spore sandbox prepare [DIR]
  spore sandbox request allow-domain|allow-write|exclude-command VALUE --reason TEXT
  spore sandbox request disable-sandbox --reason TEXT
  spore sandbox requests [--all] [--json]
  spore sandbox approve ID [--for 7d] [--disable-sandbox]
  spore sandbox deny ID [--reason TEXT]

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
            Coordinator launches run it at exec time so a respawn picks
            up policy changes.
  import    Copy DIR's spore.toml [sandbox] section into the host
            policy, held by the secrets broker. Root or the pilot group
            only (sudo spore sandbox import ...). Every value is
            validated; a wildcard domain, a shell or interpreter in
            excluded_commands or a protected allow_write path refuses
            the whole import. enabled = false needs --disable.
  prepare   Add the sandbox placeholder names to the checkout's
            info/exclude and create an empty .gitmodules when missing
            (default DIR: the current directory). Spawns do this already.

  request   Ask for a sandbox change. Any agent may ask; the broker
            validates it with the policy's rules (exact hosts only, no
            shell or interpreter exclusions, no credential or
            guardrail write paths) and a refused change never reaches
            the operator. The operator is shown the request, the
            coordinator is told, and you are told when it is decided.
            Nothing changes until an approver approves, and an
            approved change applies from the next pane launch.
  requests  List this project's pending and recent requests (--all:
            every project).
  approve   Approve a pending request (root or the sandbox approver
            group only: sudo spore sandbox approve ID). --for limits
            how long it holds (12h, 7d, 2w; default until removed).
            A disable-sandbox request needs --disable-sandbox.
  deny      Deny a pending request (same callers).

spore.toml [sandbox] is advisory: panes render from the host policy
only, so an agent editing spore.toml changes nothing until an operator
imports it. See docs/sandbox.md.
`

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
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		js, err := sandbox.PaneJSON(*project)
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
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if _, err := os.Stat(filepath.Join(*project, "spore.toml")); err != nil {
			fmt.Fprintf(os.Stderr, "spore sandbox: %v\n", err)
			return 1
		}
		js, err := sandbox.PaneJSON(*project)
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
	case "request":
		return runSandboxRequest(args[1:])
	case "requests":
		return runSandboxRequests(args[1:])
	case "approve":
		return runSandboxApprove(args[1:])
	case "deny":
		return runSandboxDeny(args[1:])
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

// parseInterspersed parses fs over args with flags allowed after
// positional arguments, and returns the positionals.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func needBroker(cmd string) bool {
	if secrets.PolicyBrokerAvailable() {
		return true
	}
	fmt.Fprintf(os.Stderr, "spore sandbox %s: %v (sandbox requests live in the broker)\n", cmd, secrets.ErrUnavailable)
	return false
}

func runSandboxRequest(args []string) int {
	fs := flag.NewFlagSet("sandbox request", flag.ContinueOnError)
	reason := fs.String("reason", "", "why the change is needed (required)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	want := 2
	if len(pos) > 0 && pos[0] == "disable-sandbox" {
		want = 1
	}
	if len(pos) != want || strings.TrimSpace(*reason) == "" {
		fmt.Fprint(os.Stderr, sandboxUsage)
		return 2
	}
	kind, value := pos[0], ""
	if want == 2 {
		value = pos[1]
	}
	if !needBroker("request") {
		return 1
	}
	d := secrets.SandboxOpData{Kind: kind, Value: value, Reason: *reason, Session: os.Getenv("SPORE_ROLE")}
	r, out, err := secrets.RequestSandboxChange("", "", d)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore sandbox request: %v\n", err)
		return 1
	}
	fmt.Print(out)
	if root, err := task.MainRepoRoot(os.Getenv("SPORE_PROJECT_ROOT")); err == nil {
		if err := hooks.NoticeSandboxRequest(root, hooks.SandboxNotice{
			ID: r.ID, Project: r.Project, Change: r.Describe(), Reason: r.Reason, Requester: r.Requester, Status: r.Status,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "spore sandbox request: notify: %v (the fleet retries)\n", err)
		}
	}
	fmt.Println("Wait for the decision: you are told in your inbox. Do not retry the blocked command meanwhile.")
	return 0
}

func runSandboxRequests(args []string) int {
	fs := flag.NewFlagSet("sandbox requests", flag.ContinueOnError)
	all := fs.Bool("all", false, "every project, not just this one")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return 2
	}
	if !needBroker("requests") {
		return 1
	}
	project := ""
	if !*all {
		probe := secrets.Request{}
		secrets.Claim(&probe)
		project = probe.Project
	}
	reqs, err := secrets.SandboxRequests(project)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore sandbox requests: %v\n", err)
		return 1
	}
	if *asJSON {
		b, _ := json.MarshalIndent(reqs, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if len(reqs) == 0 {
		fmt.Println("no sandbox requests")
		return 0
	}
	now := time.Now()
	for _, r := range reqs {
		by := r.Requester
		if by == "" {
			by = r.RequestedBy
		}
		line := fmt.Sprintf("%s  %-8s  [%s] %s  by %s, %s ago", r.ID, r.Status, r.Project, r.Describe(), by, now.Sub(r.RequestedAt).Round(time.Minute))
		if r.Status != secrets.StatusPending && r.DecidedBy != "" {
			line += fmt.Sprintf("; %s by %s", r.Status, r.DecidedBy)
			if r.ExpiresAt != nil {
				line += " until " + r.ExpiresAt.Format(time.RFC3339)
			}
		}
		fmt.Println(line)
		fmt.Println("      reason:", r.Reason)
		if r.DecisionReason != "" {
			fmt.Println("      decision:", r.DecisionReason)
		}
	}
	return 0
}

func runSandboxApprove(args []string) int {
	fs := flag.NewFlagSet("sandbox approve", flag.ContinueOnError)
	span := fs.String("for", "", "how long the approval holds (12h, 7d, 2w); default until removed")
	disable := fs.Bool("disable-sandbox", false, "required to approve a disable-sandbox request")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprint(os.Stderr, sandboxUsage)
		return 2
	}
	if !needBroker("approve") {
		return 1
	}
	_, out, err := secrets.ApproveSandboxRequest(pos[0], *span, *disable)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore sandbox approve: %v\n", err)
		return 1
	}
	fmt.Print(out)
	return 0
}

func runSandboxDeny(args []string) int {
	fs := flag.NewFlagSet("sandbox deny", flag.ContinueOnError)
	reason := fs.String("reason", "", "why it is denied (told to the requester)")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprint(os.Stderr, sandboxUsage)
		return 2
	}
	if !needBroker("deny") {
		return 1
	}
	_, out, err := secrets.DenySandboxRequest(pos[0], *reason)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore sandbox deny: %v\n", err)
		return 1
	}
	fmt.Print(out)
	return 0
}
