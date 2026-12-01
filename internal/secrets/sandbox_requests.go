package secrets

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/versality/spore/internal/sandbox"
)

// Request statuses.
const (
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusDenied   = "denied"
	// StatusExpired is a request nobody decided within pendingMaxAge.
	StatusExpired = "expired"
)

const (
	requestsFileName   = "sandbox-requests.json"
	requestsVersion    = 1
	maxReasonLen       = 500
	maxPendingPerProj  = 20
	maxPendingPerAgent = 5
	pendingMaxAge      = 7 * 24 * time.Hour
	maxAlsoRequesters  = 10
	decidedRetention   = 14 * 24 * time.Hour
	maxStoredRequests  = 500
	maxDecisionReasons = 300
)

// SandboxRequest is one agent-initiated sandbox change and what became
// of it. Requester is the task slug the caller claimed (agents share a
// uid, so it is a label, not proof); RequestedBy is the peer the
// broker saw.
type SandboxRequest struct {
	ID        string `json:"id"`
	Project   string `json:"project"`
	Kind      string `json:"kind"`
	Value     string `json:"value,omitempty"`
	Reason    string `json:"reason"`
	Requester string `json:"requester,omitempty"`
	// AlsoRequesters asked for the same change while it was pending;
	// they are told the decision too.
	AlsoRequesters []string  `json:"also_requesters,omitempty"`
	Session        string    `json:"session,omitempty"`
	RequestedBy    string    `json:"requested_by"`
	RequestedAt    time.Time `json:"requested_at"`

	Status         string     `json:"status"`
	DecidedBy      string     `json:"decided_by,omitempty"`
	DecidedAt      *time.Time `json:"decided_at,omitempty"`
	DecisionReason string     `json:"decision_reason,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

// Describe is the change as one line.
func (r SandboxRequest) Describe() string {
	if r.Value == "" {
		return r.Kind
	}
	return r.Kind + " " + r.Value
}

// SandboxOpData is the Request.Data of the sandbox request ops.
type SandboxOpData struct {
	// OpSandboxRequest.
	Kind    string `json:"kind,omitempty"`
	Value   string `json:"value,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Session string `json:"session,omitempty"`
	// OpSandboxApprove and OpSandboxDeny.
	ID string `json:"id,omitempty"`
	// OpSandboxApprove: how long the approval holds ("" = until
	// removed); DisableSandbox must match a disable-sandbox request.
	For            string `json:"for,omitempty"`
	DisableSandbox bool   `json:"disable_sandbox,omitempty"`
}

type requestFile struct {
	Version  int              `json:"version"`
	Requests []SandboxRequest `json:"requests"`
}

func (s *Server) requestsPath() string { return filepath.Join(s.cfg.StateDir, requestsFileName) }

// loadRequests reads the store; the caller holds s.policyMu.
func (s *Server) loadRequests() (*requestFile, error) {
	b, err := os.ReadFile(s.requestsPath())
	if errors.Is(err, os.ErrNotExist) {
		return &requestFile{Version: requestsVersion}, nil
	}
	if err != nil {
		return nil, err
	}
	var f requestFile
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.requestsPath(), err)
	}
	if f.Version != requestsVersion {
		return nil, fmt.Errorf("%s: version %d, want %d", s.requestsPath(), f.Version, requestsVersion)
	}
	now := s.now().UTC()
	for i := range f.Requests {
		if r := &f.Requests[i]; r.Status == StatusPending && now.Sub(r.RequestedAt) > pendingMaxAge {
			r.Status, r.DecidedBy, r.DecidedAt = StatusExpired, "broker", &now
		}
	}
	return &f, nil
}

// saveRequests prunes old decided entries and writes the store
// atomically; the caller holds s.policyMu.
func (s *Server) saveRequests(f *requestFile) error {
	now := s.now()
	kept := f.Requests[:0]
	for _, r := range f.Requests {
		if r.Status != StatusPending && r.DecidedAt != nil && now.Sub(*r.DecidedAt) > decidedRetention {
			continue
		}
		kept = append(kept, r)
	}
	if len(kept) > maxStoredRequests {
		kept = kept[len(kept)-maxStoredRequests:]
	}
	f.Requests = kept
	f.Version = requestsVersion
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.cfg.StateDir, "."+requestsFileName+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.requestsPath())
}

func (f *requestFile) find(id string) *SandboxRequest {
	for i := range f.Requests {
		if f.Requests[i].ID == id {
			return &f.Requests[i]
		}
	}
	return nil
}

func newRequestID(f *requestFile) string {
	for {
		var b [4]byte
		_, _ = rand.Read(b[:])
		id := "sr-" + hex.EncodeToString(b[:])
		if f.find(id) == nil {
			return id
		}
	}
}

var (
	labelOK = regexp.MustCompile(`^[A-Za-z0-9._/:@-]{1,80}$`)
	slugOK  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
)

// cleanLabel keeps a caller-supplied session name only when it is
// plain: it is shown to the operator and written into notices.
func cleanLabel(v string) string {
	if labelOK.MatchString(v) {
		return v
	}
	return ""
}

// cleanSlug keeps a caller-supplied task slug only when it is one
// plain path segment: the fleet tick uses it to find the task's inbox.
func cleanSlug(v string) string {
	if slugOK.MatchString(v) {
		return v
	}
	return ""
}

func checkReason(reason string, max int) (string, error) {
	reason = strings.TrimSpace(reason)
	if len(reason) > max {
		return "", fmt.Errorf("reason over %d bytes", max)
	}
	for _, r := range reason {
		if !unicode.IsPrint(r) {
			return "", errors.New("reason has a control or non-printable character (one line only)")
		}
	}
	return reason, nil
}

func decodeOpData(req Request) (SandboxOpData, error) {
	var d SandboxOpData
	if len(req.Data) == 0 {
		return d, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(req.Data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return d, fmt.Errorf("bad request data: %w", err)
	}
	return d, nil
}

func requestReply(r SandboxRequest, stdout string) Response {
	b, _ := json.Marshal(r)
	return Response{Stdout: stdout, Data: b}
}

// sandboxRequest queues a change for an approver. It is validated with
// the policy's rules first: a refused kind never reaches the operator.
func (s *Server) sandboxRequest(c Caller, req Request) Response {
	d, err := decodeOpData(req)
	if err != nil {
		return Response{Error: "sandbox-request: " + err.Error()}
	}
	if !sandbox.ValidProjectName(req.Project) {
		return Response{Error: fmt.Sprintf("sandbox-request: bad project name %q", req.Project)}
	}
	if _, ok := s.cfg.Projects[req.Project]; !ok {
		return Response{Error: fmt.Sprintf("sandbox-request: project %q is not served by this broker", req.Project)}
	}
	if err := sandbox.ValidateChange(d.Kind, d.Value, s.agentHome); err != nil {
		return Response{Error: "refused: " + err.Error()}
	}
	reason, err := checkReason(d.Reason, maxReasonLen)
	if err != nil {
		return Response{Error: "sandbox-request: " + err.Error()}
	}
	if reason == "" {
		return Response{Error: "sandbox-request: --reason is required"}
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	f, err := s.loadRequests()
	if err != nil {
		return Response{Error: "sandbox-request: " + err.Error()}
	}
	slug := cleanSlug(req.Task)
	asker := slug
	if asker == "" {
		asker = c.Name
	}
	pending, mine := 0, 0
	for i := range f.Requests {
		r := &f.Requests[i]
		if r.Status != StatusPending || r.Project != req.Project {
			continue
		}
		if r.Kind == d.Kind && r.Value == d.Value {
			if slug != "" && slug != r.Requester && !slices.Contains(r.AlsoRequesters, slug) && len(r.AlsoRequesters) < maxAlsoRequesters {
				r.AlsoRequesters = append(r.AlsoRequesters, slug)
				done := *r
				if err := s.saveRequests(f); err != nil {
					return Response{Error: "sandbox-request: " + err.Error()}
				}
				return requestReply(done, fmt.Sprintf("%s: already pending; you are told the decision too\n", done.ID))
			}
			return requestReply(*r, fmt.Sprintf("%s: already pending\n", r.ID))
		}
		pending++
		if r.Requester == asker || (r.Requester == "" && r.RequestedBy == asker) {
			mine++
		}
	}
	if mine >= maxPendingPerAgent {
		return Response{Error: fmt.Sprintf("sandbox-request: %d of your requests are already pending for %s; wait for the operator to decide them", mine, req.Project)}
	}
	if pending >= maxPendingPerProj {
		return Response{Error: fmt.Sprintf("sandbox-request: %d requests already pending for %s; wait for the operator to decide them", pending, req.Project)}
	}
	r := SandboxRequest{
		ID: newRequestID(f), Project: req.Project, Kind: d.Kind, Value: d.Value, Reason: reason,
		Requester: slug, Session: cleanLabel(d.Session),
		RequestedBy: c.Name, RequestedAt: s.now().UTC(), Status: StatusPending,
	}
	f.Requests = append(f.Requests, r)
	if err := s.saveRequests(f); err != nil {
		return Response{Error: "sandbox-request: " + err.Error()}
	}
	return requestReply(r, fmt.Sprintf("%s: queued for operator approval\n", r.ID))
}

// sandboxRequests lists the stored requests, oldest first, for
// req.Project (every project when empty, for root, pilots and
// approvers). The project of an agent's call is its own claim, so this
// keeps an accidental read of other projects' requests out, not a
// determined one.
func (s *Server) sandboxRequests(c Caller, req Request) (Response, []byte) {
	if req.Project == "" && !c.Approver && !c.Pilot {
		return Response{Error: "sandbox-requests: name a project (only root, pilots and approvers list every project's requests)"}, nil
	}
	s.policyMu.Lock()
	f, err := s.loadRequests()
	s.policyMu.Unlock()
	if err != nil {
		return Response{Error: "sandbox-requests: " + err.Error()}, nil
	}
	out := []SandboxRequest{}
	for _, r := range f.Requests {
		if req.Project == "" || r.Project == req.Project {
			out = append(out, r)
		}
	}
	b, _ := json.Marshal(out)
	return Response{Data: b}, nil
}

func (s *Server) refuseNonApprover(c Caller, verb string) (Response, bool) {
	if c.Approver {
		return Response{}, false
	}
	return Response{Error: fmt.Sprintf("refused: only root or the sandbox approver group (%s) may %s sandbox requests", s.cfg.ApproverGroup(), verb)}, true
}

// sandboxApprove applies a pending request to the host policy. The
// caller check comes first so a refused caller learns nothing about
// the request. Validation runs again: the rules may have tightened
// since the request was made.
func (s *Server) sandboxApprove(c Caller, req Request) Response {
	if resp, refused := s.refuseNonApprover(c, "approve"); refused {
		return resp
	}
	d, err := decodeOpData(req)
	if err != nil {
		return Response{Error: "sandbox-approve: " + err.Error()}
	}
	var span time.Duration
	if d.For != "" {
		if span, err = sandbox.ParseSpan(d.For); err != nil {
			return Response{Error: "sandbox-approve: --for: " + err.Error()}
		}
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	f, err := s.loadRequests()
	if err != nil {
		return Response{Error: "sandbox-approve: " + err.Error()}
	}
	r := f.find(d.ID)
	switch {
	case r == nil:
		return Response{Error: fmt.Sprintf("sandbox-approve: no request %q", d.ID)}
	case r.Status != StatusPending:
		return Response{Error: fmt.Sprintf("sandbox-approve: %s is already %s", r.ID, r.Status)}
	case r.Kind == sandbox.KindDisableSandbox && !d.DisableSandbox:
		return Response{Error: fmt.Sprintf("sandbox-approve: %s turns the sandbox off for %s; approve it with --disable-sandbox", r.ID, r.Project)}
	case r.Kind != sandbox.KindDisableSandbox && d.DisableSandbox:
		return Response{Error: fmt.Sprintf("sandbox-approve: --disable-sandbox given but %s is %s", r.ID, r.Describe())}
	}
	pol, err := sandbox.ReadPolicy(s.policyPath())
	if err != nil {
		return Response{Error: err.Error() + " (fix or remove the file first)"}
	}
	now := s.now().UTC()
	ap := sandbox.Approval{ApprovedBy: c.Name, ApprovedAt: now}
	if span > 0 {
		exp := now.Add(span)
		ap.ExpiresAt = &exp
	}
	held, err := pol.Apply(r.Project, r.Kind, r.Value, ap, s.agentHome, now)
	if err != nil {
		return Response{Error: "sandbox-approve: " + err.Error()}
	}
	if err := sandbox.WritePolicy(s.policyPath(), pol); err != nil {
		return Response{Error: "sandbox-approve: " + err.Error()}
	}
	r.Status, r.DecidedBy, r.DecidedAt, r.ExpiresAt = StatusApproved, c.Name, &now, held.ExpiresAt
	done := *r
	if err := s.saveRequests(f); err != nil {
		return Response{Error: fmt.Sprintf("sandbox-approve: policy updated but the request file did not save (%v); approving %s again is safe", err, done.ID)}
	}
	until := "until removed"
	if held.ExpiresAt != nil {
		until = "until " + held.ExpiresAt.Format(time.RFC3339)
	}
	if !held.ApprovedAt.Equal(now) {
		until += " (an existing approval that lasts longer was kept)"
	}
	return requestReply(done, fmt.Sprintf("%s: approved %s for %s, %s; the next pane launch picks it up\n", done.ID, done.Describe(), done.Project, until))
}

// sandboxDeny closes a pending request without changing the policy.
func (s *Server) sandboxDeny(c Caller, req Request) Response {
	if resp, refused := s.refuseNonApprover(c, "deny"); refused {
		return resp
	}
	d, err := decodeOpData(req)
	if err != nil {
		return Response{Error: "sandbox-deny: " + err.Error()}
	}
	why, err := checkReason(d.Reason, maxDecisionReasons)
	if err != nil {
		return Response{Error: "sandbox-deny: " + err.Error()}
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	f, err := s.loadRequests()
	if err != nil {
		return Response{Error: "sandbox-deny: " + err.Error()}
	}
	r := f.find(d.ID)
	switch {
	case r == nil:
		return Response{Error: fmt.Sprintf("sandbox-deny: no request %q", d.ID)}
	case r.Status != StatusPending:
		return Response{Error: fmt.Sprintf("sandbox-deny: %s is already %s", r.ID, r.Status)}
	}
	now := s.now().UTC()
	r.Status, r.DecidedBy, r.DecidedAt, r.DecisionReason = StatusDenied, c.Name, &now, why
	done := *r
	if err := s.saveRequests(f); err != nil {
		return Response{Error: "sandbox-deny: " + err.Error()}
	}
	return requestReply(done, fmt.Sprintf("%s: denied %s for %s\n", done.ID, done.Describe(), done.Project))
}
