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
	if !strings.Contains(msg, "/usr/local/bin/spore-coordinator-launch") {
		t.Errorf("message must exec the coordinator-launch shim, got:\n%s", msg)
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

// LedgerVerdict must read rows written before the force band existed
// (no force_cap / force_fired keys) and count a force-only firing as a
// working hook.
func TestLedgerVerdictOldAndForceRows(t *testing.T) {
	dir := t.TempDir()
	ledgerFile := filepath.Join(dir, "ledger.jsonl")
	rows := "" +
		// Old-shape row: session crossed soft cap, fired hard. Not broken.
		`{"ts":"t","session_id":"old-ok","ctx":191000,"soft_cap":150000,"hard_cap":190000,"soft_fired":false,"hard_fired":true}` + "\n" +
		// New-shape row: crossed soft cap, only force fired. Not broken.
		`{"ts":"t","session_id":"force-ok","ctx":201000,"soft_cap":150000,"hard_cap":190000,"force_cap":200000,"soft_fired":false,"hard_fired":false,"force_fired":true}` + "\n"
	if err := os.WriteFile(ledgerFile, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	if broken, sids := LedgerVerdict(ledgerFile, 150000, 2); broken {
		t.Errorf("verdict broken=%v (%s), want working hook", broken, sids)
	}

	// Two trailing signal sessions that never fired anything: broken.
	rows += `{"ts":"t","session_id":"dead1","ctx":160000,"soft_cap":150000,"hard_cap":190000,"soft_fired":false,"hard_fired":false}` + "\n"
	rows += `{"ts":"t","session_id":"dead2","ctx":160000,"soft_cap":150000,"hard_cap":190000,"soft_fired":false,"hard_fired":false}` + "\n"
	if err := os.WriteFile(ledgerFile, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, sids := LedgerVerdict(ledgerFile, 150000, 2)
	if !broken {
		t.Fatal("verdict working, want broken after two silent signal sessions")
	}
	if !strings.Contains(sids, "dead1") || !strings.Contains(sids, "dead2") {
		t.Errorf("broken sessions = %q, want dead1 dead2", sids)
	}
}

// A hard cap raised through [coordinator] hard_cap past the default
// force cap must not put the force band below the finish-unit band:
// the force cap moves up with it, keeping the default spacing.
func TestDefaultsKeepForceAboveARaisedHardCap(t *testing.T) {
	got := Config{HardCap: 400000, StateDir: t.TempDir()}.Defaults()
	if got.ForceCap <= got.HardCap {
		t.Errorf("Defaults gave force %d <= hard %d", got.ForceCap, got.HardCap)
	}
	if got.SoftCap >= got.HardCap {
		t.Errorf("Defaults gave soft %d >= hard %d", got.SoftCap, got.HardCap)
	}
	def := Config{StateDir: t.TempDir()}.Defaults()
	if def.SoftCap != DefaultSoftCap || def.HardCap != DefaultHardCap || def.ForceCap != DefaultForceCap {
		t.Errorf("unset caps = %d/%d/%d, want the defaults", def.SoftCap, def.HardCap, def.ForceCap)
	}
}

func TestDefaultsKeepSoftBelowHardWhenOnlyOneCapIsSet(t *testing.T) {
	for _, c := range []Config{{HardCap: 250000}, {SoftCap: 450000}} {
		got := Config{SoftCap: c.SoftCap, HardCap: c.HardCap, StateDir: t.TempDir()}.Defaults()
		if got.SoftCap >= got.HardCap {
			t.Errorf("from %d/%d: Defaults gave soft %d >= hard %d", c.SoftCap, c.HardCap, got.SoftCap, got.HardCap)
		}
	}
}
