package main

import (
	"fmt"
	"io"
	"os"
)

// presenceCommands is the dispatch table of `spore presence`: one line
// per subcommand, each in its own presence_<name>_cmd.go.
var presenceCommands = []struct {
	name, summary string
	run           func(args []string) int
}{
	{"reply", "Answer a talk message (run by the coordinator).", runPresenceReply},
	{"serve", "Serve the push-to-talk page on loopback.", runPresenceServe},
}

func presenceUsage(w io.Writer) {
	fmt.Fprint(w, "spore presence - optional add-on; every feature is off until you switch it on\n\nUsage:\n  spore presence <subcommand> [args]\n\nSubcommands:\n")
	for _, c := range presenceCommands {
		fmt.Fprintf(w, "  %-8s %s\n", c.name, c.summary)
	}
}

func runPresence(args []string) int {
	if len(args) == 0 {
		presenceUsage(os.Stderr)
		return 2
	}
	switch args[0] {
	case "-h", "--help", "help":
		presenceUsage(os.Stdout)
		return 0
	}
	for _, c := range presenceCommands {
		if c.name == args[0] {
			return c.run(args[1:])
		}
	}
	fmt.Fprintf(os.Stderr, "spore presence: unknown subcommand %q\n\n", args[0])
	presenceUsage(os.Stderr)
	return 2
}
