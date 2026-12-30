package tokenmonitor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsCoordinator(t *testing.T) {
	cases := []struct {
		inbox    string
		stateDir string
		want     bool
	}{
		{"/state/coord", "/state/coord", true},
		{"/state/coord/myproj/inbox", "/state/coord", true},
		{"/state/wt/slug/inbox", "/state/coord", false},
		{"", "/state/coord", false},
	}
	for _, tc := range cases {
		cfg := Config{Inbox: tc.inbox, StateDir: tc.stateDir}
		if got := cfg.IsCoordinator(); got != tc.want {
			t.Errorf("IsCoordinator(%q, %q) = %v, want %v", tc.inbox, tc.stateDir, got, tc.want)
		}
	}
}

func TestCheckSkipsNonCoordinator(t *testing.T) {
	cfg := Config{
		Inbox:    "/some/other/path",
		StateDir: "/state/coord",
	}
	result := Check(cfg, HookPayload{})
	if result.Level != "skip" {
		t.Errorf("expected skip, got %s", result.Level)
	}
}

func TestCheckHardCap(t *testing.T) {
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "transcript")
	os.MkdirAll(transcriptDir, 0o700)
	f := filepath.Join(transcriptDir, "session.jsonl")

	line := `{"type":"assistant","message":{"role":"assistant","content":[],"usage":{"input_tokens":195000,"output_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`
	os.WriteFile(f, []byte(line+"\n"), 0o644)

	stateDir := filepath.Join(dir, "state")
	cfg := Config{
		SoftCap:  150000,
		HardCap:  190000,
		ForceCap: 200000,
		StateDir: stateDir,
		Inbox:    stateDir,
	}

	result := Check(cfg, HookPayload{SessionID: "test", TranscriptPath: f})
	if result.Level != "hard" {
		t.Errorf("expected hard, got %s", result.Level)
	}
	if !result.ShouldFire {
		t.Error("expected ShouldFire = true")
	}
	if result.Ctx != 195000 {
		t.Errorf("Ctx = %d, want 195000", result.Ctx)
	}
	if !strings.Contains(result.Message, "Do not start new investigations") {
		t.Errorf("hard message must carry finish-unit semantics, got:\n%s", result.Message)
	}
	if !strings.Contains(result.Message, "Finish the unit currently in flight") {
		t.Errorf("hard message must allow finishing the in-flight unit, got:\n%s", result.Message)
	}
	assertRespawnPaneMessage(t, result.Message)

	// No marker for the hard band: fires again on the next Stop.
	again := Check(cfg, HookPayload{SessionID: "test", TranscriptPath: f})
	if !again.ShouldFire || again.Level != "hard" {
		t.Errorf("hard must fire on every Stop, got level=%s fire=%v", again.Level, again.ShouldFire)
	}
}

func TestCheckForceCap(t *testing.T) {
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "transcript")
	os.MkdirAll(transcriptDir, 0o700)
	f := filepath.Join(transcriptDir, "session.jsonl")

	line := `{"type":"assistant","message":{"role":"assistant","content":[],"usage":{"input_tokens":205000,"output_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`
	os.WriteFile(f, []byte(line+"\n"), 0o644)

	stateDir := filepath.Join(dir, "state")
	cfg := Config{
		SoftCap:  150000,
		HardCap:  190000,
		ForceCap: 200000,
		StateDir: stateDir,
		Inbox:    stateDir,
	}

	result := Check(cfg, HookPayload{SessionID: "test-force", TranscriptPath: f})
	if result.Level != "force" {
		t.Errorf("expected force, got %s", result.Level)
	}
	if !result.ShouldFire {
		t.Error("expected ShouldFire = true")
	}
	if !strings.Contains(result.Message, "regardless of") {
		t.Errorf("force message must demand an unconditional wrap, got:\n%s", result.Message)
	}
	assertRespawnPaneMessage(t, result.Message)

	again := Check(cfg, HookPayload{SessionID: "test-force", TranscriptPath: f})
	if !again.ShouldFire || again.Level != "force" {
		t.Errorf("force must fire on every Stop, got level=%s fire=%v", again.Level, again.ShouldFire)
	}
}

func TestCheckSoftCap(t *testing.T) {
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "transcript")
	os.MkdirAll(transcriptDir, 0o700)
	f := filepath.Join(transcriptDir, "session.jsonl")

	line := `{"type":"assistant","message":{"role":"assistant","content":[],"usage":{"input_tokens":160000,"output_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`
	os.WriteFile(f, []byte(line+"\n"), 0o644)

	stateDir := filepath.Join(dir, "state")
	cfg := Config{
		SoftCap:  150000,
		HardCap:  190000,
		StateDir: stateDir,
		Inbox:    stateDir,
	}

	result := Check(cfg, HookPayload{SessionID: "test-soft", TranscriptPath: f})
	if result.Level != "soft" {
		t.Errorf("expected soft, got %s", result.Level)
	}
	if !result.ShouldFire {
		t.Error("expected ShouldFire = true on first soft crossing")
	}
	assertRespawnPaneMessage(t, result.Message)

	result2 := Check(cfg, HookPayload{SessionID: "test-soft", TranscriptPath: f})
	if result2.Level != "ok" {
		t.Errorf("expected ok on second check (soft marker exists), got %s", result2.Level)
	}
	if result2.ShouldFire {
		t.Error("expected ShouldFire = false on second soft check")
	}
}

func TestCheckBelowCapsBuildsNoRespawn(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "session.jsonl")
	line := `{"type":"assistant","message":{"role":"assistant","content":[],"usage":{"input_tokens":50000,"output_tokens":1000}}}`
	if err := os.WriteFile(f, []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{SoftCap: 150000, StateDir: dir, Inbox: dir, Respawn: func() string {
		t.Error("respawn command built below the caps")
		return ""
	}}
	if result := Check(cfg, HookPayload{SessionID: "quiet", TranscriptPath: f}); result.ShouldFire {
		t.Errorf("fired: %s", result.Message)
	}
}

func TestCheckOk(t *testing.T) {
	dir := t.TempDir()
	transcriptDir := filepath.Join(dir, "transcript")
	os.MkdirAll(transcriptDir, 0o700)
	f := filepath.Join(transcriptDir, "session.jsonl")

	line := `{"type":"assistant","message":{"role":"assistant","content":[],"usage":{"input_tokens":50000,"output_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`
	os.WriteFile(f, []byte(line+"\n"), 0o644)

	stateDir := filepath.Join(dir, "state")
	cfg := Config{
		SoftCap:  150000,
		HardCap:  190000,
		StateDir: stateDir,
		Inbox:    stateDir,
	}

	result := Check(cfg, HookPayload{SessionID: "test-ok", TranscriptPath: f})
	if result.Level != "ok" {
		t.Errorf("expected ok, got %s", result.Level)
	}
}

// assertRespawnPaneMessage checks the wrap-up message instructs the
// coordinator agent to respawn the pane (preserving the tmux session
// and any attached SSH client) rather than killing the session.
func assertRespawnPaneMessage(t *testing.T, msg string) {
	t.Helper()
	if !strings.Contains(msg, "tmux respawn-pane -k") {
		t.Errorf("message must instruct respawn-pane -k, got:\n%s", msg)
	}
	if !strings.Contains(msg, `"$(tmux display-message -p '#S'):0"`) {
		t.Errorf("message must self-target via display-message, got:\n%s", msg)
	}
	if !strings.Contains(msg, `'exec claude --dangerously-skip-permissions'`) {
		t.Errorf("message must exec the default agent when Respawn is unset, got:\n%s", msg)
	}
	if strings.Contains(msg, "/usr/local/bin") {
		t.Errorf("message must not name a host path, got:\n%s", msg)
	}
	if strings.Contains(msg, "tmux kill-session") {
		t.Errorf("message must not instruct kill-session (drops attached SSH), got:\n%s", msg)
	}
}

func TestAppendLedger(t *testing.T) {
	dir := t.TempDir()
	ledgerFile := filepath.Join(dir, "ledger.jsonl")
	cfg := Config{
		StateDir:   dir,
		LedgerFile: ledgerFile,
	}
	cfg = cfg.Defaults()
	appendLedger(cfg, "sess1", 100000, false, false, false)
	appendLedger(cfg, "sess1", 201000, false, false, true)

	content, err := os.ReadFile(ledgerFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), `"force_fired":true`) {
		t.Errorf("expected a force_fired row, got:\n%s", content)
	}
}

func TestRespawnCommandUsesConfiguredLauncher(t *testing.T) {
	cfg := Config{Respawn: func() string { return `exec /opt/launch "$(cat 'role.md')"` }}
	got := cfg.RespawnCommand()
	want := `tmux respawn-pane -k -t "$(tmux display-message -p '#S'):0" 'exec /opt/launch "$(cat '\''role.md'\'')"'`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestCoordinatorStateDirHonorsXDGStateHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", xdg)
	if got, want := defaultStateDir(), filepath.Join(xdg, "spore", "coordinator"); got != want {
		t.Errorf("defaultStateDir() = %q, want %q", got, want)
	}
}

func TestNoStateBaseMatchesNoCoordinator(t *testing.T) {
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", "")
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	if c := (Config{Inbox: "/any/inbox"}).Defaults(); c.IsCoordinator() {
		t.Errorf("IsCoordinator with StateDir %q = true", c.StateDir)
	}
}
