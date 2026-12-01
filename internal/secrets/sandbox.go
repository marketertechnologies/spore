package secrets

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/versality/spore/internal/sandbox"
)

func init() {
	sandbox.HostPolicy = SandboxPolicy
}

// PolicyReport is OpSandbox's reply for every project: Error is set
// when the policy file is unreadable (every project then gets the
// floor).
type PolicyReport struct {
	Error    string                       `json:"error,omitempty"`
	Projects map[string]sandbox.Effective `json:"projects"`
}

func (s *Server) policyPath() string {
	return filepath.Join(s.cfg.StateDir, sandbox.PolicyFileName)
}

func (s *Server) sandboxPolicy(req Request) (Response, []byte) {
	s.policyMu.Lock()
	pol, err := sandbox.ReadPolicy(s.policyPath())
	s.policyMu.Unlock()
	now := s.now()
	var v any
	switch {
	case req.Project == "":
		rep := PolicyReport{Projects: map[string]sandbox.Effective{}}
		if err != nil {
			rep.Error = err.Error()
		} else {
			for name := range pol.Projects {
				rep.Projects[name] = pol.Effective(name, s.agentHome, now)
			}
		}
		v = rep
	case err != nil:
		e := sandbox.Floor()
		e.Problems = []string{err.Error() + "; every project gets the floor"}
		v = e
	default:
		v = pol.Effective(req.Project, s.agentHome, now)
	}
	b, merr := json.Marshal(v)
	if merr != nil {
		return Response{Error: merr.Error()}, nil
	}
	return Response{Data: b}, nil
}

func (s *Server) sandboxImport(c Caller, req Request) Response {
	if !c.Pilot {
		return Response{Error: "refused: only root or the pilot group may change the host sandbox policy (sudo spore sandbox import)"}
	}
	var ir sandbox.ImportRequest
	if err := json.Unmarshal(req.Data, &ir); err != nil {
		return Response{Error: "sandbox-import: " + err.Error()}
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	pol, err := sandbox.ReadPolicy(s.policyPath())
	if err != nil {
		return Response{Error: err.Error() + " (fix or remove the file first)"}
	}
	if err := pol.Import(req.Project, ir, c.Name, s.agentHome, s.now()); err != nil {
		return Response{Error: err.Error()}
	}
	if err := sandbox.WritePolicy(s.policyPath(), pol); err != nil {
		return Response{Error: err.Error()}
	}
	e := pol.Effective(req.Project, s.agentHome, s.now())
	b, _ := json.Marshal(e)
	return Response{Stdout: fmt.Sprintf("%s: imported into %s\n", req.Project, s.policyPath()), Data: b}
}

// policySocket is the broker socket the sandbox policy is fetched
// from. SPORE_SECRETS_SOCKET is ignored on a host with the broker
// config installed: an agent must not point its spawns at a stand-in
// broker that serves a wider policy.
func policySocket() string {
	if os.Getenv("SPORE_SECRETS_SOCKET") != "" && !testing.Testing() {
		if _, err := os.Stat(DefaultConfigPath); err == nil {
			return DefaultSocketPath
		}
	}
	return SocketPath()
}

// SandboxPolicy fetches project's effective host sandbox policy from
// the broker. sandbox.ErrNoHostPolicy means no broker listens.
func SandboxPolicy(project string) (sandbox.Effective, error) {
	sock := policySocket()
	if fi, err := os.Stat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		return sandbox.Floor(), sandbox.ErrNoHostPolicy
	}
	resp, _, err := callSocket(sock, Request{Op: OpSandbox, Project: project}, nil, 10*time.Second)
	if errors.Is(err, ErrUnavailable) {
		return sandbox.Floor(), sandbox.ErrNoHostPolicy
	}
	if err != nil {
		return sandbox.Floor(), err
	}
	var e sandbox.Effective
	if err := json.Unmarshal(resp.Data, &e); err != nil {
		return sandbox.Floor(), fmt.Errorf("secrets broker: sandbox policy: %w", err)
	}
	return e, nil
}

// SandboxReport fetches every project's effective host sandbox policy.
func SandboxReport() (PolicyReport, error) {
	sock := policySocket()
	if fi, err := os.Stat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		return PolicyReport{}, sandbox.ErrNoHostPolicy
	}
	resp, _, err := callSocket(sock, Request{Op: OpSandbox}, nil, 10*time.Second)
	if errors.Is(err, ErrUnavailable) {
		return PolicyReport{}, sandbox.ErrNoHostPolicy
	}
	if err != nil {
		return PolicyReport{}, err
	}
	var rep PolicyReport
	if err := json.Unmarshal(resp.Data, &rep); err != nil {
		return PolicyReport{}, fmt.Errorf("secrets broker: sandbox policy: %w", err)
	}
	return rep, nil
}

// SandboxImport asks the broker to replace project's host policy entry
// with req. Only root or the pilot group succeed.
func SandboxImport(project string, req sandbox.ImportRequest) (string, sandbox.Effective, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return "", sandbox.Effective{}, err
	}
	resp, _, err := callSocket(policySocket(), Request{Op: OpSandboxImport, Project: project, Data: b}, nil, 30*time.Second)
	if err != nil {
		return "", sandbox.Effective{}, err
	}
	var e sandbox.Effective
	_ = json.Unmarshal(resp.Data, &e)
	return resp.Stdout, e, nil
}
