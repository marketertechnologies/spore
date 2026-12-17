package secrets

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/versality/spore/internal/sandbox"
)

func importData(t *testing.T, ir sandbox.ImportRequest) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(ir)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSandboxImportPilotOnly(t *testing.T) {
	s := startServer(t, testConfig(t))
	ir := sandbox.ImportRequest{Config: sandbox.Config{Enabled: true, AllowDomains: []string{"rubygems.pkg.github.com"}}}
	resp, _ := s.dispatch(agent, Request{Op: OpSandboxImport, Project: "alpha", Data: importData(t, ir)}, nil)
	if !strings.Contains(resp.Error, "refused") {
		t.Fatalf("agent import: %+v", resp)
	}
	if _, err := os.Stat(s.policyPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused import wrote the policy: %v", err)
	}
	resp, _ = s.dispatch(pilot, Request{Op: OpSandboxImport, Project: "alpha", Data: importData(t, ir)}, nil)
	if resp.Error != "" {
		t.Fatalf("pilot import: %s", resp.Error)
	}
	pol, err := sandbox.ReadPolicy(s.policyPath())
	if err != nil {
		t.Fatal(err)
	}
	if x := pol.Projects["alpha"].AllowDomains[0]; x.ApprovedBy != "root" || x.Value != "rubygems.pkg.github.com" {
		t.Fatalf("stored = %+v", x)
	}
	bad := sandbox.ImportRequest{Config: sandbox.Config{Enabled: true, ExcludedCommands: []string{"bash *"}, AllowDomains: []string{"*"}}}
	resp, _ = s.dispatch(pilot, Request{Op: OpSandboxImport, Project: "alpha", Data: importData(t, bad)}, nil)
	if !strings.Contains(resp.Error, "bash") || !strings.Contains(resp.Error, `"*"`) {
		t.Fatalf("invalid import: %+v", resp)
	}
}

// Agents (the agent uid) fetch their policy over the socket; the
// client re-validates what comes back.
func TestSandboxPolicyOverSocket(t *testing.T) {
	c := testConfig(t)
	s := startServer(t, c)
	if e, err := SandboxPolicy("alpha"); err != nil || !reflect.DeepEqual(e, sandbox.Floor()) {
		t.Fatalf("no policy file: %+v %v", e, err)
	}
	now := time.Now()
	pol := &sandbox.Policy{Projects: map[string]*sandbox.ProjectPolicy{
		"alpha": {
			AllowDomains:     []sandbox.Extra{{Value: "pkg.example.com"}, {Value: "*"}},
			ExcludedCommands: []sandbox.Extra{{Value: "spore-with-secrets *"}},
		},
		"beta": {Disabled: &sandbox.Approval{ApprovedBy: "root", ApprovedAt: now}},
	}}
	if err := sandbox.WritePolicy(s.policyPath(), pol); err != nil {
		t.Fatal(err)
	}
	e, err := SandboxPolicy("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if !e.Enabled || !reflect.DeepEqual(e.AllowDomains, []string{"pkg.example.com"}) || len(e.Problems) != 1 {
		t.Fatalf("alpha = %+v", e)
	}
	rep, err := SandboxReport()
	if err != nil || rep.Error != "" || rep.Projects["beta"].Enabled || len(rep.Projects) != 2 {
		t.Fatalf("report = %+v %v", rep, err)
	}
	if err := os.WriteFile(s.policyPath(), []byte("{broken"), 0o640); err != nil {
		t.Fatal(err)
	}
	e, err = SandboxPolicy("alpha")
	if err != nil || !e.Enabled || e.AllowDomains != nil || len(e.Problems) != 1 {
		t.Fatalf("broken policy must fail closed: %+v %v", e, err)
	}
	if rep, _ := SandboxReport(); rep.Error == "" {
		t.Fatal("broken policy: report has no error")
	}
	resp, _ := s.dispatch(pilot, Request{Op: OpSandboxImport, Project: "alpha", Data: importData(t, sandbox.ImportRequest{Config: sandbox.Config{Enabled: true}})}, nil)
	if !strings.Contains(resp.Error, "fix or remove") {
		t.Fatalf("import over a broken file: %+v", resp)
	}
}

func TestSandboxPolicyNoBroker(t *testing.T) {
	t.Setenv("SPORE_SECRETS_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	if _, err := SandboxPolicy("alpha"); !errors.Is(err, sandbox.ErrNoHostPolicy) {
		t.Fatalf("err = %v, want ErrNoHostPolicy", err)
	}
	if sandbox.HostPolicy == nil {
		t.Fatal("the secrets package must register the host policy source")
	}
}
