package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	spore "github.com/versality/spore"
	"github.com/versality/spore/internal/coordinator/tokenmonitor"
	"github.com/versality/spore/internal/fleet"
	"github.com/versality/spore/internal/hooks"
	"github.com/versality/spore/internal/sporetoml"
)

const coordinatorUsage = `spore coordinator - coordinator support commands

Usage:
  spore coordinator <subcommand> [flags]

Subcommands:
  start           Spawn the coordinator tmux session (idempotent).
  stop            Kill the coordinator tmux session.
  restart         Stop then start.
  status          Print whether the coordinator session is alive.
  swap            Respawn the coordinator under another driver (claude|codex).
  agents          List swap drivers: current, available, or missing.
  role-brief      Render the coordinator role brief to stdout.
  state           List state.md blocks and archive done ones host-side.
  token-monitor   Stop-hook: check coordinator context budget. Caps
                  in tokens, each from its env var, else spore.toml
                  [coordinator], else the default:
                    soft         $SPORE_COORDINATOR_TOKEN_SOFT   token_soft   250000
                    finish-unit  $SPORE_COORDINATOR_TOKEN_WRAP   token_wrap   290000
                    force        $SPORE_COORDINATOR_TOKEN_FORCE  token_force  300000
                  Setting force alone moves the unset caps with it
                  (finish-unit = force - 10000, soft = force - 50000).
                  It checks only when a turn ends: leave headroom
                  between force and the model's context window, and
                  keep every cap inside the window of the model in
                  use. The respawn command it prints relaunches the
                  configured agent ($SPORE_COORDINATOR_AGENT, else
                  [coordinator] driver).
`

func runCoordinator(args []string) int {
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, coordinatorUsage)
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "start", "restart", "status", "swap":
		if cwd, err := os.Getwd(); err == nil {
			sporetoml.WarnUnknown(os.Stderr, "spore coordinator "+sub, cwd)
		}
	}
	switch sub {
	case "-h", "--help", "help":
		fmt.Print(coordinatorUsage)
		return 0
	case "start":
		return runCoordinatorStart(rest)
	case "stop":
		return runCoordinatorStop(rest)
	case "restart":
		return runCoordinatorRestart(rest)
	case "status":
		return runCoordinatorStatus(rest)
	case "swap":
		return runCoordinatorSwap(rest)
	case "agents":
		return runCoordinatorAgents(rest)
	case "role-brief":
		return runCoordinatorRoleBrief(rest)
	case "state":
		return runCoordinatorState(rest)
	case "token-monitor":
		return runCoordinatorTokenMonitor(rest)
	default:
		fmt.Fprintf(os.Stderr, "spore coordinator: unknown subcommand %q\n\n%s", sub, coordinatorUsage)
		return 2
	}
}

func runCoordinatorStart(args []string) int {
	fs := flag.NewFlagSet("coordinator start", flag.ContinueOnError)
	wait := fs.Bool("wait", false, "block until the coordinator session exits")
	pollSec := fs.Int("poll-sec", 5, "poll interval for --wait, in seconds")
	help := fs.Bool("h", false, "show help")
	helpLong := fs.Bool("help", false, "show help")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator start:", err)
		return 2
	}
	if *help || *helpLong {
		fmt.Println("spore coordinator start - spawn the coordinator tmux session")
		fmt.Println("  --wait        block until the session dies (one poll every --poll-sec)")
		fmt.Println("  --poll-sec N  poll interval for --wait (default 5)")
		return 0
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: spore coordinator start [--wait] [--poll-sec N]")
		return 2
	}

	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator start:", err)
		return 1
	}

	session, spawned, err := fleet.EnsureCoordinator(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator start:", err)
		return 1
	}
	if spawned {
		fmt.Printf("coordinator: spawned %s\n", session)
	} else {
		fmt.Printf("coordinator: already running %s\n", session)
	}

	if !*wait {
		return 0
	}
	if *pollSec < 1 {
		*pollSec = 1
	}
	for fleet.CoordinatorAlive(root) {
		time.Sleep(time.Duration(*pollSec) * time.Second)
	}
	fmt.Printf("coordinator: %s exited\n", session)
	return 0
}

func runCoordinatorStop(args []string) int {
	fs := flag.NewFlagSet("coordinator stop", flag.ContinueOnError)
	help := fs.Bool("h", false, "show help")
	helpLong := fs.Bool("help", false, "show help")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator stop:", err)
		return 2
	}
	if *help || *helpLong {
		fmt.Println("spore coordinator stop - kill the coordinator tmux session (idempotent)")
		return 0
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: spore coordinator stop")
		return 2
	}

	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator stop:", err)
		return 1
	}
	session := fleet.CoordinatorSessionName(root)
	if fleet.ReapCoordinator(root) {
		fmt.Printf("coordinator: killed %s\n", session)
		return 0
	}
	fmt.Printf("coordinator: not running (%s)\n", session)
	return 0
}

func runCoordinatorRestart(args []string) int {
	fs := flag.NewFlagSet("coordinator restart", flag.ContinueOnError)
	help := fs.Bool("h", false, "show help")
	helpLong := fs.Bool("help", false, "show help")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator restart:", err)
		return 2
	}
	if *help || *helpLong {
		fmt.Println("spore coordinator restart - stop then start")
		return 0
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: spore coordinator restart")
		return 2
	}
	if code := runCoordinatorStop(nil); code != 0 {
		return code
	}
	return runCoordinatorStart(nil)
}

func runCoordinatorStatus(args []string) int {
	fs := flag.NewFlagSet("coordinator status", flag.ContinueOnError)
	help := fs.Bool("h", false, "show help")
	helpLong := fs.Bool("help", false, "show help")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator status:", err)
		return 2
	}
	if *help || *helpLong {
		fmt.Println("spore coordinator status - print whether the coordinator session is alive")
		return 0
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: spore coordinator status")
		return 2
	}

	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator status:", err)
		return 1
	}
	session := fleet.CoordinatorSessionName(root)
	cfg := fleet.LoadCoordinatorConfigWarn(root)
	alive := fleet.CoordinatorAlive(root)

	state := "down"
	if alive {
		state = "up"
	}
	fmt.Printf("coordinator: %s (%s)\n", state, session)
	if cfg.Driver != "" {
		fmt.Printf("  driver: %s\n", cfg.Driver)
	}
	if cfg.Model != "" {
		fmt.Printf("  model:  %s\n", cfg.Model)
	}
	if cfg.Brief != "" {
		fmt.Printf("  brief:  %s\n", cfg.Brief)
	}
	if alive {
		return 0
	}
	return 3
}

func runCoordinatorRoleBrief(args []string) int {
	fs := flag.NewFlagSet("coordinator role-brief", flag.ContinueOnError)
	rolePath := fs.String("role", "", "path to role file (default: bundled role.md)")
	consumerPath := fs.String("consumer", "", "optional consumer overlay appended after a separator")
	help := fs.Bool("h", false, "show help")
	helpLong := fs.Bool("help", false, "show help")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator role-brief:", err)
		return 2
	}
	if *help || *helpLong {
		fmt.Println("spore coordinator role-brief - render the coordinator role brief")
		fmt.Println("  --role <path>      path to role file (default: bundled role.md)")
		fmt.Println("  --consumer <path>  consumer overlay appended after the role file")
		return 0
	}

	role, err := readRole(*rolePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spore coordinator role-brief: %v\n", err)
		return 1
	}

	out := role
	if *consumerPath != "" {
		consumer, err := os.ReadFile(*consumerPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spore coordinator role-brief: %v\n", err)
			return 1
		}
		out = joinRoleConsumer(role, consumer)
	}
	os.Stdout.Write(out)
	return 0
}

// readRole returns the role file at path or, when path is empty, the
// embedded BundledCoordinatorRole shipped with the spore binary.
func readRole(path string) ([]byte, error) {
	if path == "" {
		return spore.BundledCoordinatorRole, nil
	}
	return os.ReadFile(path)
}

// joinRoleConsumer concatenates the role and consumer payloads with one
// blank line between them. Trailing newlines on the role are normalised
// so the join produces exactly one blank line regardless of whether the
// inputs end in `\n`, `\n\n`, or no trailing newline at all.
func joinRoleConsumer(role, consumer []byte) []byte {
	r := trimTrailingNewlines(role)
	out := make([]byte, 0, len(r)+2+len(consumer))
	out = append(out, r...)
	out = append(out, '\n', '\n')
	out = append(out, consumer...)
	return out
}

func trimTrailingNewlines(b []byte) []byte {
	for len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b
}

func runCoordinatorTokenMonitor(_ []string) int {
	body, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "spore coordinator token-monitor: read stdin:", err)
		return 1
	}

	var payload tokenmonitor.HookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0
	}

	root := os.Getenv("SPORE_PROJECT_ROOT")
	if root == "" {
		root, _ = os.Getwd()
	}
	toml, loadErr := fleet.LoadCoordinatorConfig(root)
	caps, capErr := tokenmonitor.ResolveCaps(toml.TokenCaps)
	cfg := tokenmonitor.Config{
		Inbox:    os.Getenv("SPORE_TASK_INBOX"),
		SoftCap:  caps.Soft,
		HardCap:  caps.Wrap,
		ForceCap: caps.Force,
		Respawn:  fleet.CoordinatorRespawnShell(root),
	}

	result := tokenmonitor.Check(cfg, payload)
	if result.ShouldFire {
		// CoordinatorRespawnShell already put the config warning on
		// stderr.
		fmt.Fprint(os.Stderr, result.Message)
		return 2
	}
	// Claude Code and codex drop stderr on exit 0; systemMessage is
	// what reaches the operator. The hook also runs in sessions that
	// are not the coordinator: stay silent there.
	if warn := cmp.Or(loadErr, capErr); warn != nil && result.Level != "skip" {
		_ = json.NewEncoder(os.Stdout).Encode(hooks.Response{
			SystemMessage: "spore: warning: " + strings.ReplaceAll(warn.Error(), "\n", "; "),
		})
	}
	return 0
}
