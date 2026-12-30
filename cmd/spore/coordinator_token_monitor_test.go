package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/versality/spore/internal/hooks"
)

// TestCoordinatorTokenMonitorHook pipes a Stop payload into the CLI (a
// symlink to this test binary, see TestMain) over a scratch project.
func TestCoordinatorTokenMonitorHook(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "spore")
	if err := os.Symlink(self, bin); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		code           int
		stdout, stderr string
		ledger         string
	}
	run := func(t *testing.T, toml string, ctx int, inbox string) outcome {
		t.Helper()
		root, state := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "spore.toml"), []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		transcript := filepath.Join(state, "session.jsonl")
		line := fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","usage":{"input_tokens":%d}}}`, ctx)
		if err := os.WriteFile(transcript, []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if inbox == "" {
			inbox = filepath.Join(state, "inbox")
		}
		cmd := exec.Command(bin, "coordinator", "token-monitor")
		cmd.Env = append(os.Environ(),
			"SPORE_PROJECT_ROOT="+root,
			"SPORE_COORDINATOR_STATE_DIR="+state,
			"SPORE_TASK_INBOX="+inbox,
			"SPORE_COORDINATOR_ROLE=/r/role.md",
		)
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"session_id":"s1","transcript_path":%q}`, transcript))
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		var exit *exec.ExitError
		if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		ledger, _ := os.ReadFile(filepath.Join(state, "token-monitor.jsonl"))
		return outcome{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String(), string(ledger)}
	}

	t.Run("configured caps", func(t *testing.T) {
		got := run(t, "[coordinator]\ntoken_force = 750000\n", 408000, "")
		if got.code != 0 || got.stdout != "" {
			t.Errorf("code=%d stdout=%q stderr=%q", got.code, got.stdout, got.stderr)
		}
		if want := `"soft_cap":700000,"hard_cap":740000,"force_cap":750000`; !strings.Contains(got.ledger, want) {
			t.Errorf("ledger %q lacks %s", got.ledger, want)
		}
	})

	const bad = "[coordinator]\ntoken_force = \"lots\"\n"

	t.Run("bad config warns through systemMessage", func(t *testing.T) {
		got := run(t, bad, 1000, "")
		var resp hooks.Response
		if err := json.Unmarshal([]byte(got.stdout), &resp); err != nil {
			t.Fatalf("stdout %q: %v", got.stdout, err)
		}
		if got.code != 0 || !strings.Contains(resp.SystemMessage, `token_force = "lots" ignored`) {
			t.Errorf("code=%d systemMessage=%q", got.code, resp.SystemMessage)
		}
		if !strings.Contains(got.ledger, `"force_cap":300000`) {
			t.Errorf("monitor not running on the defaults: %q", got.ledger)
		}
	})

	t.Run("bad config still fires", func(t *testing.T) {
		got := run(t, bad, 310000, "")
		if got.code != 2 || got.stdout != "" {
			t.Errorf("code=%d stdout=%q", got.code, got.stdout)
		}
		for _, want := range []string{`token_force = "lots" ignored`, "force cap 300000"} {
			if strings.Count(got.stderr, want) != 1 {
				t.Errorf("stderr wants %q once:\n%s", want, got.stderr)
			}
		}
	})

	t.Run("silent outside the coordinator", func(t *testing.T) {
		got := run(t, bad, 310000, "/elsewhere/inbox")
		if got.code != 0 || got.stdout != "" || got.ledger != "" {
			t.Errorf("code=%d stdout=%q ledger=%q", got.code, got.stdout, got.ledger)
		}
	})
}
