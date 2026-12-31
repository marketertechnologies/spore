// Command spore is the kernel CLI: compose agent instructions from a
// rule pool, drive the bootstrap stage gates, manage tasks, run lints
// and hooks, and wrap nixos-anywhere for fresh-server installs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	spore "github.com/versality/spore"
	"github.com/versality/spore/internal/align"
	"github.com/versality/spore/internal/composer"
	"github.com/versality/spore/internal/ghapp"
	"github.com/versality/spore/internal/infect"
	"github.com/versality/spore/internal/lang"
	"github.com/versality/spore/internal/task"
)

const usage = `spore - LLM-coding-agent harness kernel

Usage:
  spore <command> [flags]

Commands:
  version    Print the spore version.
  compose    Render agent instructions from a consumer's rule list.
  task       Manage tasks (new, ls, start, pause, block, done, tell).
  fleet      Run the worker fleet against the task queue (up/down/status).
  align      Track and exit the pilot-agent alignment period.
  bootstrap  Walk a fresh project through the stage gates.
  install    Drop the spore skills into .claude/skills/ and .agents/skills/.
  config     Check spore.toml for unknown sections and keys.
  infect     Bootstrap a fresh server with NixOS via nixos-anywhere.
  lint       Run portable lints over the working tree.
  hooks      Install or run claude-code / git hooks.
  budget     Track rolling 5h + 7d Anthropic spend; gate Stop on cap crossings.
  coordinator  Coordinator session lifecycle (start/stop/restart/status) plus support hooks.
  worker     Worker support hooks (token-monitor).
  migrate    Apply pending host-state migrations bundled with the CLI.
  recipes    Browse the embedded recipe library (ls / show <name>).
  show       Open <path>[:<line>[:<col>]] in the connected editor.
  code       Editor helpers (workspace: VS Code multi-root of all worktrees).
  gh         Act on GitHub as the project's GitHub App (config, token, exec).
  report     Morning digest: the events ledger plus live task and fleet state.
  doctor     Drift checks (binary, managed settings, Claude Code, units, secrets).
  sandbox    Claude Code sandbox settings for spore panes (settings, prepare).
  secrets    Use project secrets through the secrets broker without reading them.
  presence   Reach and be reached by a host you are away from (spore presence help).
`

const lintUsage = `spore lint - run portable lints over the working tree

Usage:
  spore lint [--root <path>]

Flags:
  --root   Repo root to lint. Defaults to the current directory.

Exits non-zero when any lint reports an issue. Advisory findings
print to stderr with a "warn:" prefix and do not fail the run.

spore.toml [lint] keys (all optional, integers):
  root_line_limit    Root CLAUDE.md / AGENTS.md line cap. Unset: warn
                     above 200 lines, fail above 400.
  root_char_limit    Root file char cap (default 40000).
  subdir_line_limit  Subdirectory CLAUDE.md / AGENTS.md cap (default 150).
`

const hooksUsage = `spore hooks - install or run kernel hooks

Usage:
  spore hooks <subcommand> [args]

Subcommands:
  install                Wire core.hooksPath to a generated dir under .git/.
  commit-msg <file>      Run the em-dash check on a commit message file.
  pretooluse             Read a claude-code PreToolUse JSON request from
                         stdin, write the response JSON to stdout.
  stop                   Read a claude-code Stop JSON request from stdin,
                         write the (currently no-op) response JSON.
  engineer-check         Stop-hook for role-loop engineer panes: run the
                         [fleet.roles.engineer] check on a new engineer
                         response, exit 2 with the failure tail.
                         Reads $SPORE_ROLE / $SPORE_PROJECT_ROOT /
                         $SPORE_TASK_SLUG; a no-op anywhere else.
  settings [--managed-file PATH]
                         Read a hook binding JSON from stdin, emit a
                         deterministic settings.json to stdout. Bindings
                         the managed settings file already runs (default
                         /etc/claude-code/managed-settings.d/50-spore.json,
                         when present; "" disables) are left out.
                         permissions.deny merges the kernel defaults
                         with spore.toml [permissions] at the repo root.
  settings --managed [--spore PATH] [--hooks-dir DIR] [--marketplace DIR]
                         Emit the host-wide managed settings drop-in:
                         spore's hooks plus permissions.deny. --marketplace
                         also registers DIR as the spore plugin marketplace
                         and enables spore@spore.
  prune-settings --file PATH [--managed-file PATH]
                         Back up PATH, then drop the hooks and deny rules
                         the managed settings file provides. No-op when
                         nothing matches.
  codex-config [--spore PATH]
                         Emit the user-level Codex hooks.json
                         ($CODEX_HOME/hooks.json) to stdout.
  watch-inbox [slug]          Stop-hook: block on inbox, exit 2 on message.
                              With no slug, reads $SPORE_TASK_INBOX. Also
                              acks the last turn's messages and clears
                              this pane's usage-limit/login alert.
  stop-failure                StopFailure hook (a turn ended in an API
                              error): put the turn's inbox messages back
                              and, on a usage limit or expired login,
                              alert the coordinator and the operator once.
  watch-inbox --codex [--pid N]
                              Long-running sidecar: deliver $SPORE_TASK_INBOX
                              envelopes to this session's codex thread via
                              ` + "`codex queue`" + ` ($SPORE_CODEX_BIN overrides the
                              binary). Exits when pid N is gone.
  codex-session-start         Codex SessionStart hook: record the payload
                              session_id as this session's thread id.
  notify-coordinator [project]
                              Write a poke to the coordinator's project inbox.
                              With no project (the Notification hook), reads
                              $WT_PROJECT and the hook payload on stdin, and
                              forwards only a worker notification that needs
                              attention, collapsing bursts of the same type
                              and message.
`

const infectUsage = `spore infect - bootstrap a fresh server with NixOS via nixos-anywhere

Usage:
  spore infect <ip> --ssh-key <path> [--repo <local-path>] [--flake <path-or-attr>] [--hostname <name>] [--user <user>]
                                      [--coordinator-agent claude|codex] [--coordinator-model <model>]
                                      [--coordinator-effort <effort>]

Flags:
  --ssh-key   Path to the private SSH key to install with (required).
              The .pub sibling is installed as the post-install root and spore key.
  --repo      Local repo checkout to copy to /home/spore/<basename> after install.
              The copy includes .git and excludes .env* secrets and build artifacts.
  --flake     Path or flake-ref (with optional #attr) to use. Defaults
              to the bundled minimal flake at bootstrap/flake.
  --hostname  networking.hostName for the bundled flake. Default "nixos".
              Ignored when --flake is supplied.
  --user      SSH user nixos-anywhere connects as. Default "root".
  --coordinator-agent
              Agent provider for the first coordinator. Default "claude".
  --coordinator-model
              Model passed to the coordinator agent. Empty uses that CLI's default.
  --coordinator-effort
              Codex reasoning effort for the coordinator. Default "high".

WARNING: the target host is wiped during install. Only point this at a
freshly provisioned VM that has no data worth keeping.
`

func main() {
	task.SetFetchAuth(ghapp.FetchEnv)
	task.SetBrokerFetch(brokerFetch)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "-h", "--help", "help":
		fmt.Print(usage)
	case "-v", "--version", "version":
		fmt.Println(spore.BuildVersion())
	case "compose":
		if err := runCompose(args); err != nil {
			fmt.Fprintln(os.Stderr, "spore compose:", err)
			os.Exit(1)
		}
	case "task":
		if err := runTask(args); err != nil {
			fmt.Fprintln(os.Stderr, "spore task:", err)
			os.Exit(1)
		}
	case "fleet":
		if err := runFleet(args); err != nil {
			fmt.Fprintln(os.Stderr, "spore fleet:", err)
			os.Exit(1)
		}
	case "infect":
		os.Exit(runInfect(args))
	case "lint":
		os.Exit(runLint(args))
	case "hooks":
		os.Exit(runHooks(args))
	case "align":
		if err := runAlign(args); err != nil {
			fmt.Fprintln(os.Stderr, "spore align:", err)
			os.Exit(1)
		}
	case "bootstrap":
		err := runBootstrap(args)
		if errors.Is(err, errBootstrapBlocked) {
			os.Exit(exitBootstrapBlocked)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "spore bootstrap:", err)
			os.Exit(1)
		}
	case "install":
		os.Exit(runInstall(args))
	case "report":
		os.Exit(runReportMain(args))
	case "doctor":
		os.Exit(runDoctorMain(args))
	case "config":
		os.Exit(runConfig(args))
	case "budget":
		os.Exit(runBudget(args))
	case "coordinator":
		os.Exit(runCoordinator(args))
	case "worker":
		os.Exit(runWorker(args))
	case "migrate":
		os.Exit(runMigrate(args))
	case "recipes":
		os.Exit(runRecipes(args))
	case "show":
		os.Exit(runShow(args))
	case "code":
		os.Exit(runCode(args))
	case "gh":
		os.Exit(runGH(args))
	case "sandbox":
		os.Exit(runSandbox(args))
	case "secrets":
		os.Exit(runSecrets(args))
	case "presence":
		os.Exit(runPresence(args))
	default:
		fmt.Fprintf(os.Stderr, "spore: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
}

func runCompose(args []string) error {
	fs := flag.NewFlagSet("compose", flag.ContinueOnError)
	consumer := fs.String("consumer", "", "consumer name (file under <rules>/consumers/<name>.txt)")
	rulesDir := fs.String("rules", "rules", "rule pool directory")
	write := fs.Bool("write", false, "write the targets and .claude/rules files under --root and delete stale generated rule files, instead of printing the root body")
	outRoot := fs.String("root", ".", "project root: predicates (rails, align) read it, and --write outputs land under it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *consumer == "" {
		return fmt.Errorf("--consumer is required")
	}

	consumerPath := filepath.Join(*rulesDir, "consumers", *consumer+".txt")
	root, err := filepath.Abs(*outRoot)
	if err != nil {
		return err
	}
	alignActive, err := align.Active(root)
	if err != nil {
		return err
	}
	opts := composer.Options{Predicates: map[string]bool{
		"align": alignActive,
		"rails": lang.IsRails(root),
	}}
	r, err := composer.Render(*rulesDir, consumerPath, opts)
	if err != nil {
		return err
	}
	if !*write {
		if len(r.Rules) > 0 || r.Mirror == composer.MirrorImport {
			fmt.Fprintf(os.Stderr, "spore compose: stdout is the root body only (%d path-scoped rule(s), mirror %s); use --write to render every file\n", len(r.Rules), r.Mirror)
		}
		_, err = os.Stdout.WriteString(r.Root)
		return err
	}
	res, err := composer.Write(*outRoot, r)
	if err != nil {
		return err
	}
	for _, p := range res.Written {
		fmt.Println("wrote", p)
	}
	for _, p := range res.Removed {
		fmt.Println("removed stale", p)
	}
	return nil
}

// boolFlag mirrors the unexported interface stdlib `flag` uses to tell
// bool flags (which never consume a following arg) from value flags.
type boolFlag interface {
	flag.Value
	IsBoolFlag() bool
}

// reorderFlagsFirst moves `-` / `--` tokens to the head of args so
// stdlib flag (which stops at the first non-flag) accepts the
// title-first ordering documented in the task new / ls help. Bare
// `--` is honoured: tokens after it stay in place as positional.
//
// Non-bool flags written in split form (`--ssh-key path`) keep their
// value attached during the reorder so the value does not get
// reinterpreted as a positional. fs is consulted to distinguish bool
// from value flags; unknown names are also treated as value flags so
// flag.Parse reports the unknown name without swallowing a positional.
func reorderFlagsFirst(fs *flag.FlagSet, args []string) []string {
	var flags, positional []string
	passthrough := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if passthrough {
			positional = append(positional, a)
			continue
		}
		if a == "--" {
			passthrough = true
			positional = append(positional, a)
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			continue
		}
		flags = append(flags, a)
		if strings.Contains(a, "=") {
			continue
		}
		name := strings.TrimLeft(a, "-")
		if isBoolFlag(fs, name) {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return append(flags, positional...)
}

func isBoolFlag(fs *flag.FlagSet, name string) bool {
	if fs == nil {
		return false
	}
	f := fs.Lookup(name)
	if f == nil {
		return false
	}
	bf, ok := f.Value.(boolFlag)
	return ok && bf.IsBoolFlag()
}

// runInfect parses `spore infect` flags, runs the install, and
// returns the process exit code (mirroring nixos-anywhere's exit when
// the wrapped command failed).
func runInfect(args []string) int {
	fs := flag.NewFlagSet("infect", flag.ContinueOnError)
	sshKey := fs.String("ssh-key", "", "path to the private SSH key (required)")
	repo := fs.String("repo", "", "local repo checkout to copy after install")
	flake := fs.String("flake", "", "path or flake-ref (default: bundled minimal flake)")
	hostname := fs.String("hostname", infect.DefaultHostname, "networking.hostName for the bundled flake")
	user := fs.String("user", infect.DefaultUser, "SSH user nixos-anywhere connects as")
	coordinatorAgent := fs.String("coordinator-agent", infect.DefaultCoordinatorAgent, "coordinator agent provider: claude or codex")
	coordinatorModel := fs.String("coordinator-model", "", "model passed to the coordinator agent")
	coordinatorEffort := fs.String("coordinator-effort", infect.DefaultCoordinatorEffort, "codex reasoning effort for the coordinator")
	help := fs.Bool("h", false, "show help")
	helpLong := fs.Bool("help", false, "show help")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(reorderFlagsFirst(fs, args)); err != nil {
		fmt.Fprintln(os.Stderr, "spore infect:", err)
		fmt.Fprint(os.Stderr, infectUsage)
		return 2
	}
	if *help || *helpLong {
		fmt.Print(infectUsage)
		return 0
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "spore infect: expected exactly one positional <ip>")
		fmt.Fprint(os.Stderr, infectUsage)
		return 2
	}
	if strings.TrimSpace(*sshKey) == "" {
		fmt.Fprintln(os.Stderr, "spore infect: --ssh-key is required")
		return 2
	}
	c := infect.Config{
		IP:                fs.Arg(0),
		SSHKey:            *sshKey,
		Repo:              *repo,
		Flake:             *flake,
		Hostname:          *hostname,
		User:              *user,
		CoordinatorAgent:  *coordinatorAgent,
		CoordinatorModel:  *coordinatorModel,
		CoordinatorEffort: *coordinatorEffort,
		SporeCommit:       resolveSporeCommit(),
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err := infect.Run(ctx, c, spore.BundledFlake, spore.BundledHandover, os.Stdout, os.Stderr)
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		fmt.Fprintln(os.Stderr, "spore infect:", err)
		return exitErr.ExitCode()
	}
	fmt.Fprintln(os.Stderr, "spore infect:", err)
	return 1
}

// resolveSporeCommit returns the running CLI's build commit with any
// "-dirty" suffix stripped, or "" when the CLI was built without a
// recorded commit. Used to pin the bundled flake's `spore` input at
// infect time so the freshly-installed system runs the same spore
// the operator built locally.
func resolveSporeCommit() string {
	raw := spore.BuildCommit()
	if raw == "" || raw == "unknown" {
		return ""
	}
	return strings.TrimSuffix(raw, "-dirty")
}
