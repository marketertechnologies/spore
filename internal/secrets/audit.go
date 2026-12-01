package secrets

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/versality/spore/internal/redact"
)

type auditEntry struct {
	Time  time.Time `json:"time"`
	UID   int       `json:"uid"`
	PID   int       `json:"pid"`
	User  string    `json:"user"`
	Pilot bool      `json:"pilot,omitempty"`
	// Approver is set for a caller in the sandbox approver group.
	Approver bool     `json:"approver,omitempty"`
	Op       string   `json:"op"`
	Project  string   `json:"project,omitempty"`
	Task     string   `json:"task,omitempty"`
	Profile  string   `json:"profile,omitempty"`
	Command  string   `json:"command,omitempty"`
	Args     []string `json:"args,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	// Sandbox request ops: the request id, the change and its reason
	// (agent text, redacted like arguments).
	ReqID  string `json:"req_id,omitempty"`
	Change string `json:"change,omitempty"`
	Reason string `json:"reason,omitempty"`
	Exit   int    `json:"exit"`
	Error  string `json:"error,omitempty"`
}

// audit appends one JSON line per call to <state_dir>/audit.log.
// Arguments are redacted against the caller's project secrets: an
// agent could pass a value it guessed.
func (s *Server) audit(c Caller, req Request, resp Response) {
	r := s.redactor(req.Project)
	args := make([]string, len(req.Args))
	for i, a := range req.Args {
		args[i] = r.String(a)
	}
	e := auditEntry{
		Time: s.now().UTC(), UID: c.UID, PID: c.PID, User: c.Name, Pilot: c.Pilot,
		Op: req.Op, Project: req.Project, Task: req.Task, Profile: req.Profile,
		Command: req.Command, Args: args, Branch: req.Branch, Exit: resp.Exit, Error: r.String(resp.Error),
		Approver: c.Approver && !c.Pilot,
	}
	if id, change, reason := sandboxAuditFields(req, resp); id != "" || change != "" {
		e.ReqID, e.Change, e.Reason = id, r.String(change), r.String(reason)
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(s.cfg.StateDir, "audit.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		s.logf("secrets: audit: %v", err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
	if resp.Error != "" {
		s.logf("secrets: %s uid=%d op=%s profile=%s: %s", c.Name, c.UID, req.Op, req.Profile, e.Error)
	}
}

// redactor covers the global secrets plus project's own; an unknown
// project gets every project's, so nothing slips through on a typo.
func (s *Server) redactor(project string) *redact.Redactor {
	if _, ok := s.cfg.Projects[project]; ok {
		return redact.NewFromFiles(s.cfg.envFiles(project))
	}
	files := []string{filepath.Join(s.cfg.SecretsDir, "secrets.env")}
	for name := range s.cfg.Projects {
		files = append(files, filepath.Join(s.cfg.SecretsDir, name, "secrets.env"))
	}
	return redact.NewFromFiles(files)
}

// sandboxAuditFields names the request a sandbox request op touched:
// its id (from the reply for a new request), the change and the reason
// or decision reason. Values are what validation accepted or refused.
func sandboxAuditFields(req Request, resp Response) (id, change, reason string) {
	switch req.Op {
	case OpSandboxRequest, OpSandboxApprove, OpSandboxDeny:
	default:
		return "", "", ""
	}
	d, _ := decodeOpData(req)
	id, reason = d.ID, d.Reason
	if d.Kind != "" {
		change = d.Kind
		if d.Value != "" {
			change += " " + d.Value
		}
	}
	if len(resp.Data) > 0 {
		var r SandboxRequest
		if json.Unmarshal(resp.Data, &r) == nil && r.ID != "" {
			id, change = r.ID, r.Describe()
		}
	}
	return id, change, reason
}
