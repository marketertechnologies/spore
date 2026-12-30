package main

import (
	"fmt"
	"io"
	"os"
	"sort"
)

// presenceCommands is the dispatch table of `spore presence`: one line
// per subcommand, each in its own presence_<name>_cmd.go.
var presenceCommands = map[string]func([]string) int{
	"notify": runPresenceNotify,
}

func runPresence(args []string) int {
	if len(args) > 0 {
		if run, ok := presenceCommands[args[0]]; ok {
			return run(args[1:])
		}
		switch args[0] {
		case "-h", "--help", "help":
			presenceUsage(os.Stdout)
			return 0
		}
		fmt.Fprintf(os.Stderr, "spore presence: unknown subcommand %q\n", args[0])
	}
	presenceUsage(os.Stderr)
	return 2
}

func presenceUsage(w io.Writer) {
	names := make([]string, 0, len(presenceCommands))
	for name := range presenceCommands {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Fprintln(w, "spore presence - optional add-on, off until configured\n\nUsage:")
	for _, name := range names {
		fmt.Fprintf(w, "  spore presence %s [flags]\n", name)
	}
}
