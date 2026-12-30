package main

import (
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
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stderr, presenceReplyUsage)
		return 0
	}
	to, words := replyArgs(args)
	if to == "" || (len(words) == 0 && stdin == nil) {
		fmt.Fprint(stderr, presenceReplyUsage)
		return 2
	}
	failed := func(err error) int {
		fmt.Fprintln(stderr, "spore presence reply:", err)
		return 1
	}
	text := strings.Join(words, " ")
	if len(words) == 0 {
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
	if err := store.Reply(to, text); err != nil {
		return failed(err)
	}
	fmt.Fprintln(stdout, "reply stored")
	return 0
}

// replyArgs is not a flag.FlagSet: everything after the id is text, and
// a reply that opens with a dash list must not be read as a flag.
func replyArgs(args []string) (to string, words []string) {
	switch {
	case len(args) >= 2 && args[0] == "--to":
		to, words = args[1], args[2:]
	case len(args) >= 1 && strings.HasPrefix(args[0], "--to="):
		to, words = strings.TrimPrefix(args[0], "--to="), args[1:]
	}
	if len(words) > 0 && words[0] == "--" {
		words = words[1:]
	}
	return to, words
}
