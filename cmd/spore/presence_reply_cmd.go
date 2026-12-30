package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/versality/spore/internal/presence/talk"
)

const presenceReplyUsage = `spore presence reply - answer a message sent from the talk page

Usage:
  spore presence reply --to <id> "<text>"
  spore presence reply --to <id> < answer.txt

Run by the coordinator. The page shows the reply and can read it aloud,
so keep it short and plain. Reads no settings and needs no token.
`

func runPresenceReply(args []string) int {
	var stdin io.Reader = os.Stdin
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		stdin = nil
	}
	return presenceReply(args, stdin, os.Stdout, os.Stderr)
}

// presenceReply takes a nil stdin when there is nothing to pipe from.
func presenceReply(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("presence reply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, presenceReplyUsage) }
	to := fs.String("to", "", "")
	switch err := fs.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	case *to == "" || (fs.NArg() == 0 && stdin == nil):
		fmt.Fprint(stderr, presenceReplyUsage)
		return 2
	}
	failed := func(err error) int {
		fmt.Fprintln(stderr, "spore presence reply:", err)
		return 1
	}
	text := strings.Join(fs.Args(), " ")
	if fs.NArg() == 0 {
		b, err := io.ReadAll(io.LimitReader(stdin, talk.MaxReply+1))
		if err != nil {
			return failed(err)
		}
		// Checked before trimming, so a cut-off reply is never stored.
		if len(b) > talk.MaxReply {
			return failed(fmt.Errorf("reply is longer than %d bytes; shorten it", talk.MaxReply))
		}
		text = string(b)
	}
	store, err := talk.DefaultStore()
	if err != nil {
		return failed(err)
	}
	if err := store.Reply(*to, text); err != nil {
		return failed(err)
	}
	fmt.Fprintln(stdout, "reply stored")
	return 0
}
