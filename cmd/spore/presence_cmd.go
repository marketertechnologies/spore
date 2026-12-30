package main

import (
	"fmt"
	"io"
	"os"
)

// presenceCommands is the presence add-on's dispatch table, one line
// per subcommand.
var presenceCommands = []struct {
	name, summary string
	run           func(args []string, stdout, stderr io.Writer) int
}{
	{"brief", "Say what is going on across all projects, in a few sentences.", runPresenceBrief},
}

func presenceUsage(w io.Writer) {
	fmt.Fprint(w, "spore presence - stay in touch with a host you are away from\n\nUsage:\n  spore presence <subcommand> [flags]\n\nSubcommands:\n")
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
			return c.run(args[1:], os.Stdout, os.Stderr)
		}
	}
	fmt.Fprintf(os.Stderr, "spore presence: unknown subcommand %q\n\n", args[0])
	presenceUsage(os.Stderr)
	return 2
}
