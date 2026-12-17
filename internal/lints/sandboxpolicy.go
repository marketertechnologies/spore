package lints

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/versality/spore/internal/sandbox"
)

// SandboxPolicy checks spore.toml [sandbox], which is advisory: panes
// render from the host policy. It fails on a section spore cannot parse
// or that `spore sandbox import` would refuse, and warns when the
// section differs from the host policy (an agent edit shows here, it
// does not take effect) and when the host policy turns the sandbox off.
type SandboxPolicy struct{}

func (SandboxPolicy) Name() string { return "sandbox-policy" }

func (SandboxPolicy) Run(root string) ([]Issue, error) {
	c, err := sandbox.Load(root)
	if err != nil {
		return []Issue{{Path: "spore.toml", Message: err.Error()}}, nil
	}
	var issues []Issue
	home, _ := os.UserHomeDir()
	for _, m := range sandbox.ValidateConfig(c, home) {
		issues = append(issues, Issue{Path: "spore.toml", Message: "[sandbox] " + m + ": the host policy refuses it (docs/sandbox.md)"})
	}
	name, err := sandbox.ProjectName(root)
	if err != nil {
		return append(issues, Issue{Path: "spore.toml", Warn: true, Message: err.Error()}), nil
	}
	host := sandbox.Floor()
	err = sandbox.ErrNoHostPolicy
	if sandbox.HostPolicy != nil {
		host, err = sandbox.HostPolicy(name)
	}
	switch {
	case errors.Is(err, sandbox.ErrNoHostPolicy):
		if d := sandbox.Differences(c, sandbox.Floor()); len(d) > 0 {
			issues = append(issues, Issue{Path: "spore.toml", Warn: true, Message: "[sandbox] is advisory and " + sandbox.ErrNoHostPolicy.Error() + ": panes get the bare floor (docs/sandbox.md)"})
		}
		return issues, nil
	case err != nil:
		if len(sandbox.Differences(c, sandbox.Floor())) > 0 {
			issues = append(issues, Issue{Path: "spore.toml", Warn: true, Message: "host sandbox policy: " + err.Error()})
		}
		return issues, nil
	}
	if !host.Enabled {
		issues = append(issues, Issue{Path: "spore.toml", Warn: true, Message: "the host sandbox policy turns the sandbox off for " + name + ": agent Bash commands run unsandboxed, with read access to secrets and open network (docs/sandbox.md)"})
	}
	for _, p := range host.Problems {
		issues = append(issues, Issue{Path: "spore.toml", Warn: true, Message: "host sandbox policy: " + p})
	}
	if d := sandbox.Differences(c, host); len(d) > 0 {
		issues = append(issues, Issue{Path: "spore.toml", Warn: true, Message: fmt.Sprintf("[sandbox] differs from the host policy, which panes use (%s); import it with `sudo spore sandbox import --project %s` if the operator approves", strings.Join(d, "; "), root)})
	}
	return issues, nil
}
