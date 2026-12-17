package lints

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/versality/spore/internal/sandbox"
)

func TestSandboxPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, toml string
		host       *sandbox.Effective
		hostErr    error
		want       []string
		warn       []bool
	}{
		{name: "no spore.toml, no broker"},
		{name: "on, no broker", toml: "[sandbox]\nenabled = true\n"},
		{name: "off, no broker", toml: "[sandbox]\nenabled = false\n", want: []string{"advisory"}, warn: []bool{true}},
		{name: "broken", toml: "[sandbox]\nenabled = nope\n", want: []string{"enabled"}, warn: []bool{false}},
		{name: "refused values", toml: "[sandbox]\nallow_domains = [\"*\"]\nexcluded_commands = [\"bash *\"]\n",
			hostErr: sandbox.ErrNoHostPolicy, want: []string{`"*"`, "bash", "advisory"}, warn: []bool{false, false, true}},
		{name: "matches host", toml: "[sandbox]\nallow_domains = [\"a.example.com\"]\n",
			host: &sandbox.Effective{Enabled: true, AllowDomains: []string{"a.example.com"}}},
		{name: "agent edit differs", toml: "[sandbox]\nallow_domains = [\"a.example.com\", \"b.example.com\"]\n",
			host: &sandbox.Effective{Enabled: true, AllowDomains: []string{"a.example.com"}}, want: []string{"differs from the host policy"}, warn: []bool{true}},
		{name: "host off", toml: "[sandbox]\nenabled = false\n",
			host: &sandbox.Effective{Enabled: false}, want: []string{"turns the sandbox off"}, warn: []bool{true}},
		{name: "host problems", host: &sandbox.Effective{Enabled: true, Problems: []string{"allow_domains \"*\" dropped"}},
			want: []string{"dropped"}, warn: []bool{true}},
		{name: "old broker, no section", hostErr: errors.New("unknown op")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := sandbox.HostPolicy
			t.Cleanup(func() { sandbox.HostPolicy = prev })
			sandbox.HostPolicy = nil
			if tc.host != nil || tc.hostErr != nil {
				sandbox.HostPolicy = func(string) (sandbox.Effective, error) {
					if tc.hostErr != nil {
						return sandbox.Floor(), tc.hostErr
					}
					return *tc.host, nil
				}
			}
			root := t.TempDir()
			if tc.toml != "" {
				if err := os.WriteFile(filepath.Join(root, "spore.toml"), []byte(tc.toml), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			issues, err := SandboxPolicy{}.Run(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(issues) != len(tc.want) {
				t.Fatalf("issues = %v, want %d", issues, len(tc.want))
			}
			for i, w := range tc.want {
				if !strings.Contains(issues[i].Message, w) || issues[i].Warn != tc.warn[i] {
					t.Errorf("issue %d = %+v, want %q warn=%v", i, issues[i], w, tc.warn[i])
				}
			}
		})
	}
}
