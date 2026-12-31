package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/versality/spore/internal/fleet"
	"github.com/versality/spore/internal/ghapp"
	"github.com/versality/spore/internal/secrets"
)

// testTmuxSocket: see internal/task/tmuxsocket_test.go for the
// socket-isolation rationale. Same name "default" so test calls and
// production calls (which never pass -L) target the same socket file
// inside the per-process TMUX_TMPDIR.
const testTmuxSocket = "default"

func TestMain(m *testing.M) {
	// Run as the spore CLI when exec'd through a symlink named spore,
	// so shell launch commands under test reach this build.
	if filepath.Base(os.Args[0]) == "spore" {
		main()
		os.Exit(0)
	}
	tmpdir, err := os.MkdirTemp("", "spore-tmux-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "TestMain: mkdtemp:", err)
		os.Exit(2)
	}
	if err := os.Setenv("TMUX_TMPDIR", tmpdir); err != nil {
		fmt.Fprintln(os.Stderr, "TestMain: setenv:", err)
		os.Exit(2)
	}
	_ = os.Unsetenv("TMUX")
	// Tests that want a broker start their own; the host's must stay unreachable.
	_ = os.Setenv("SPORE_SECRETS_SOCKET", filepath.Join(tmpdir, "no-broker.sock"))
	// A pane's token caps would move the bands the token-monitor tests assert.
	for _, v := range []string{"SPORE_COORDINATOR_TOKEN_SOFT", "SPORE_COORDINATOR_TOKEN_WRAP", "SPORE_COORDINATOR_TOKEN_FORCE"} {
		_ = os.Unsetenv(v)
	}
	// A coordinator swap must not fall back to the host's launcher.
	_ = os.Setenv("SPORE_COORDINATOR_HOST_LAUNCHER", filepath.Join(tmpdir, "no-host-launcher"))
	_ = os.Unsetenv("TMUX_PANE")
	// A spore pane exports its own token caps, which would override the defaults under test.
	for _, v := range []string{"SPORE_COORDINATOR_TOKEN_SOFT", "SPORE_COORDINATOR_TOKEN_WRAP", "SPORE_COORDINATOR_TOKEN_FORCE"} {
		_ = os.Unsetenv(v)
	}
	// Unset, the socket falls back to the host's live broker path.
	_ = os.Setenv("SPORE_SECRETS_SOCKET", filepath.Join(tmpdir, "no-broker.sock"))
	// Ledger writes and other state from a test must never reach the
	// host's real state dir.
	if err := os.Setenv("XDG_STATE_HOME", filepath.Join(tmpdir, "state")); err != nil {
		fmt.Fprintln(os.Stderr, "TestMain: setenv:", err)
		os.Exit(2)
	}
	// Never the host's kill switch, broker or broker marker (see the fleet TestMain).
	fleet.HostConfigPath = filepath.Join(tmpdir, "no-host-config.json")
	_ = os.Unsetenv("SPORE_FLEET_FLAG")
	_ = os.Setenv("SPORE_SECRETS_SOCKET", filepath.Join(tmpdir, "no-broker.sock"))
	ghapp.BrokerHostMarker = filepath.Join(tmpdir, "no-broker-marker")
	_ = exec.Command("tmux", "-L", testTmuxSocket, "new-session", "-d", "-s", "keepalive", "sleep 86400").Run()
	code := m.Run()
	_ = exec.Command("tmux", "-L", testTmuxSocket, "kill-server").Run()
	_ = os.RemoveAll(tmpdir)
	os.Exit(code)
}

// Without TestMain's override, a test that reaches for the broker
// would hit the host's live socket and its real GitHub App.
func TestHostBrokerUnreachable(t *testing.T) {
	p := secrets.SocketPath()
	if p == secrets.DefaultSocketPath {
		t.Fatalf("broker socket is the host default %s", p)
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatalf("broker socket %s exists", p)
	}
}
