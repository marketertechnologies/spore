package fleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/coordinator/tokenmonitor"
)

var capEnvs = []string{tokenmonitor.SoftCapEnv, tokenmonitor.WrapCapEnv, tokenmonitor.ForceCapEnv}

func clearCapEnvs(t *testing.T) {
	t.Helper()
	for _, k := range capEnvs {
		t.Setenv(k, "")
	}
}

func TestLoadCoordinatorConfigTokenCaps(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	clearCapEnvs(t)
	set := tokenmonitor.CapSettings{Soft: "650000", Wrap: "720000", Force: "750000"}
	const caps = "token_soft = 650000\ntoken_wrap = 720000 # comment\ntoken_force = 750000\n"

	t.Run("loads and survives a driver swap", func(t *testing.T) {
		// Its driver override must not reach the other subtests.
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		root := t.TempDir()
		writeSporeTOML(t, root, "[coordinator]\ndriver = \"claude\"\n"+caps)
		plan, err := planCoordinatorDriver(root, "codex", "")
		if err != nil {
			t.Fatal(err)
		}
		if plan.cfg.TokenCaps != set {
			t.Errorf("planned caps = %+v, want %+v", plan.cfg.TokenCaps, set)
		}
		if err := plan.write(); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadCoordinatorConfig(root)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Driver != "codex" || cfg.TokenCaps != set {
			t.Errorf("cfg = %+v, want codex with caps %+v", cfg, set)
		}
	})

	t.Run("bad value is reported and keeps the other keys", func(t *testing.T) {
		root := t.TempDir()
		writeSporeTOML(t, root, "[coordinator]\nmodel = \"opus\"\ntoken_force = -1\n")
		cfg, err := LoadCoordinatorConfig(root)
		if err != nil {
			t.Fatalf("a bad cap must not fail the load: %v", err)
		}
		if _, err := cfg.ResolveTokenCaps(); err == nil || !strings.Contains(err.Error(), `token_force = "-1" ignored`) {
			t.Errorf("err = %v", err)
		}
		if cfg.Model != "opus" {
			t.Errorf("Model = %q, want opus", cfg.Model)
		}
		if _, err := planCoordinatorDriver(root, "codex", ""); err != nil {
			t.Errorf("a bad cap must not block a swap: %v", err)
		}
	})

	t.Run("bad order warns and keeps the agent line", func(t *testing.T) {
		root := t.TempDir()
		writeSporeTOML(t, root, "[coordinator]\nmodel = \"opus\"\ntoken_wrap = 721000\n")
		t.Setenv("SPORE_COORDINATOR_MODEL", "")
		line, err := CoordinatorAgentLine(root)
		if err != nil || line.Settings.Model != "opus" {
			t.Errorf("line = %+v, err = %v", line, err)
		}
		var warned strings.Builder
		prev := coordinatorWarnOut
		coordinatorWarnOut = &warned
		t.Cleanup(func() { coordinatorWarnOut = prev })
		LoadCoordinatorConfigWarn(root)
		if want := "coordinator: token caps need soft < wrap < force, got 250000 / 721000"; !strings.Contains(warned.String(), want) {
			t.Errorf("warning %q lacks %q", warned.String(), want)
		}
	})

	t.Run("broken agents table keeps the caps", func(t *testing.T) {
		root := t.TempDir()
		writeSporeTOML(t, root, "[coordinator]\n"+caps+"[agents.coordinator]\neffort = \"huge\"\n")
		cfg, err := LoadCoordinatorConfig(root)
		if err == nil {
			t.Fatal("want the agents error")
		}
		if cfg.TokenCaps != set {
			t.Errorf("caps = %+v, want %+v", cfg.TokenCaps, set)
		}
	})

	t.Run("driver override rejects a cap", func(t *testing.T) {
		if _, err := parseDriverOverride("[coordinator]\ntoken_force = 1\n"); err == nil {
			t.Error("override accepted token_force")
		}
	})
}

func TestCoordinatorSessionArgsForwardsTokenCaps(t *testing.T) {
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	root := newGitRepoFor(t, "demo-project")

	clearCapEnvs(t)
	args, err := coordinatorSessionArgs(root, "s", "/role.md", CoordinatorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range capEnvs {
		if hasEnvArg(args, k) {
			t.Errorf("unset %s forwarded: %v", k, args)
		}
	}

	for i, k := range capEnvs {
		t.Setenv(k, []string{"650000", "720000", "750000"}[i])
	}
	args, err = coordinatorSessionArgs(root, "s", "/role.md", CoordinatorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range capEnvs {
		if got := envValue(args, k); got != os.Getenv(k) {
			t.Errorf("%s = %q, want %q", k, got, os.Getenv(k))
		}
	}
}

// TestCoordinatorTokenCapsSurviveSwap spawns a coordinator on the test
// tmux server with caps in the spawner's env, swaps it from an env
// without them, and reads what each agent process saw.
func TestCoordinatorTokenCapsSurviveSwap(t *testing.T) {
	requireToolchain(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SPORE_COORDINATOR_STATE_DIR", t.TempDir())
	root := newGitRepoFor(t, "caps-swap")

	out := filepath.Join(t.TempDir(), "seen")
	agent := filepath.Join(t.TempDir(), "launcher")
	script := "#!/bin/sh\n" +
		"echo \"$SPORE_COORDINATOR_PROVIDER $SPORE_COORDINATOR_TOKEN_SOFT $SPORE_COORDINATOR_TOKEN_WRAP $SPORE_COORDINATOR_TOKEN_FORCE\" >> " + out + "\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(CoordinatorAgentEnv, agent)
	t.Setenv("SPORE_COORDINATOR_PROVIDER", "")
	for i, k := range capEnvs {
		t.Setenv(k, []string{"650000", "720000", "750000"}[i])
	}

	session, spawned, err := EnsureCoordinator(root)
	if err != nil || !spawned {
		t.Fatalf("EnsureCoordinator: spawned=%v err=%v", spawned, err)
	}
	t.Cleanup(func() { ReapCoordinator(root) })

	clearCapEnvs(t)
	if _, err := SwapCoordinator(SwapSpec{Session: session, To: "codex"}); err != nil {
		t.Fatal(err)
	}

	want := []string{"650000 720000 750000", "codex 650000 720000 750000"}
	var got []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(out)
		got = got[:0]
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			got = append(got, strings.TrimSpace(line))
		}
		if len(got) == len(want) {
			break
		}
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("agents saw %q, want %q", got, want)
	}
}
