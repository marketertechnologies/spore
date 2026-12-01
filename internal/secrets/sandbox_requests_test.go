package secrets

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/versality/spore/internal/sandbox"
)

var approver = Caller{UID: 2000, Approver: true, Name: "approver"}

func opData(t *testing.T, d SandboxOpData) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func request(t *testing.T, s *Server, c Caller, project, slug string, d SandboxOpData) (SandboxRequest, Response) {
	t.Helper()
	resp, _ := s.dispatch(c, Request{Op: OpSandboxRequest, Project: project, Task: slug, Data: opData(t, d)}, nil)
	var r SandboxRequest
	if resp.Error == "" {
		if err := json.Unmarshal(resp.Data, &r); err != nil {
			t.Fatal(err)
		}
	}
	return r, resp
}

func approve(t *testing.T, s *Server, c Caller, d SandboxOpData) Response {
	t.Helper()
	resp, _ := s.dispatch(c, Request{Op: OpSandboxApprove, Data: opData(t, d)}, nil)
	return resp
}

func domainReq(host string) SandboxOpData {
	return SandboxOpData{Kind: sandbox.KindAllowDomain, Value: host, Reason: "the gem server needs it"}
}

func TestSandboxRequestRefusesInvalidChanges(t *testing.T) {
	s := startServer(t, testConfig(t))
	bad := []SandboxOpData{
		{Kind: sandbox.KindAllowDomain, Value: "*", Reason: "x"},
		{Kind: sandbox.KindAllowDomain, Value: "*.example.com", Reason: "x"},
		{Kind: sandbox.KindExcludeCommand, Value: "bash -c *", Reason: "x"},
		{Kind: sandbox.KindExcludeCommand, Value: "python3 run.py", Reason: "x"},
		{Kind: sandbox.KindAllowWrite, Value: "~/.ssh", Reason: "x"},
		{Kind: sandbox.KindAllowWrite, Value: "/var/lib/spore-secrets/state", Reason: "x"},
		{Kind: "allow-everything", Value: "x", Reason: "x"},
		{Kind: sandbox.KindDisableSandbox, Value: "x", Reason: "x"},
		{Kind: sandbox.KindAllowDomain, Value: "ok.example.com", Reason: ""},
		{Kind: sandbox.KindAllowDomain, Value: "ok.example.com", Reason: "line one\nline two"},
		{Kind: sandbox.KindAllowDomain, Value: "ok.example.com", Reason: strings.Repeat("x", 501)},
	}
	for _, d := range bad {
		if _, resp := request(t, s, agent, "alpha", "t1", d); resp.Error == "" {
			t.Errorf("request %+v was queued", d)
		}
	}
	if _, resp := request(t, s, agent, "nosuch", "t1", domainReq("ok.example.com")); !strings.Contains(resp.Error, "not served") {
		t.Errorf("unknown project: %+v", resp)
	}
	if _, resp := request(t, s, agent, "../alpha", "t1", domainReq("ok.example.com")); resp.Error == "" {
		t.Error("bad project name queued")
	}
	if _, err := os.Stat(s.requestsPath()); !os.IsNotExist(err) {
		t.Fatalf("a refused request reached the store: %v", err)
	}
	resp, _ := s.dispatch(agent, Request{Op: OpSandboxRequests, Project: "alpha"}, nil)
	if string(resp.Data) != "[]" {
		t.Fatalf("pending = %s", resp.Data)
	}
}

func TestSandboxRequestQueuesAndDedups(t *testing.T) {
	s := startServer(t, testConfig(t))
	r, resp := request(t, s, agent, "alpha", "task-1", SandboxOpData{Kind: sandbox.KindAllowDomain, Value: "pkg.example.com", Reason: "  needs the gem  ", Session: "engineer"})
	if resp.Error != "" {
		t.Fatal(resp.Error)
	}
	if r.Status != StatusPending || r.Requester != "task-1" || r.Session != "engineer" || r.RequestedBy != "agent" || r.Reason != "needs the gem" || !strings.HasPrefix(r.ID, "sr-") {
		t.Fatalf("request = %+v", r)
	}
	again, resp := request(t, s, agent, "alpha", "task-2", domainReq("pkg.example.com"))
	if resp.Error != "" || again.ID != r.ID || !strings.Contains(resp.Stdout, "already pending") {
		t.Fatalf("duplicate: %+v %+v", again, resp)
	}
	// A slug or session with odd characters is dropped, not stored.
	odd, _ := request(t, s, agent, "alpha", "x; rm -rf /", SandboxOpData{Kind: sandbox.KindAllowDomain, Value: "odd.example.com", Reason: "r", Session: "a b"})
	if odd.Requester != "" || odd.Session != "" {
		t.Fatalf("odd labels kept: %+v", odd)
	}
	// One task cannot fill the project's slots; the project ceiling
	// still holds across tasks.
	for i := 0; ; i++ {
		_, resp := request(t, s, agent, "beta", "one-task", domainReq("h"+strings.Repeat("a", i+1)+".example.com"))
		if resp.Error != "" {
			if i != maxPendingPerAgent || !strings.Contains(resp.Error, "your requests") {
				t.Fatalf("per-task cap hit at %d: %s", i, resp.Error)
			}
			break
		}
		if i > maxPendingPerAgent {
			t.Fatal("no per-task cap")
		}
	}
	if _, resp := request(t, s, agent, "beta", "other-task", domainReq("fresh.example.com")); resp.Error != "" {
		t.Fatalf("one task's flood blocked another: %s", resp.Error)
	}
	for i := 0; ; i++ {
		_, resp := request(t, s, agent, "beta", "task-"+strings.Repeat("x", i%3)+string(rune('a'+i%26))+string(rune('a'+i/26)), domainReq("p"+strings.Repeat("b", i+1)+".example.com"))
		if resp.Error != "" {
			if !strings.Contains(resp.Error, "already pending for beta") {
				t.Fatalf("project ceiling hit with %s", resp.Error)
			}
			break
		}
		if i > maxPendingPerProj {
			t.Fatal("no project ceiling")
		}
	}
	if _, resp := request(t, s, agent, "alpha", "t", domainReq("still.example.com")); resp.Error != "" {
		t.Fatalf("beta's cap blocked alpha: %s", resp.Error)
	}
}

func TestSandboxApproveRefusedForAgentAndNonApprover(t *testing.T) {
	s := startServer(t, testConfig(t))
	r, _ := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com"))
	// A pilot who is not in the approver group may not approve either:
	// the groups are separate.
	pilotOnly := Caller{UID: 3000, Pilot: true, Name: "pilot"}
	for _, c := range []Caller{agent, pilotOnly} {
		for _, d := range []SandboxOpData{{ID: r.ID}, {ID: r.ID, For: "1h"}, {ID: r.ID, DisableSandbox: true}, {ID: "sr-nosuch"}, {}} {
			if resp := approve(t, s, c, d); !strings.Contains(resp.Error, "refused") {
				t.Fatalf("%s approve %+v = %+v", c.Name, d, resp)
			}
		}
		resp, _ := s.dispatch(c, Request{Op: OpSandboxDeny, Data: opData(t, SandboxOpData{ID: r.ID})}, nil)
		if !strings.Contains(resp.Error, "refused") {
			t.Fatalf("%s deny = %+v", c.Name, resp)
		}
	}
	if _, err := os.Stat(s.policyPath()); !os.IsNotExist(err) {
		t.Fatalf("a refused approve wrote the policy: %v", err)
	}
	f, err := s.loadRequests()
	if err != nil || f.find(r.ID).Status != StatusPending {
		t.Fatalf("request after refusals: %+v %v", f, err)
	}
}

func TestSandboxApproveApplies(t *testing.T) {
	s := startServer(t, testConfig(t))
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	r, _ := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com"))
	w, _ := request(t, s, agent, "alpha", "t1", SandboxOpData{Kind: sandbox.KindAllowWrite, Value: "/var/cache/gems", Reason: "cache"})

	resp := approve(t, s, approver, SandboxOpData{ID: r.ID, For: "7d"})
	if resp.Error != "" {
		t.Fatal(resp.Error)
	}
	if resp := approve(t, s, Caller{UID: 0, Pilot: true, Approver: true, Name: "root"}, SandboxOpData{ID: w.ID}); resp.Error != "" {
		t.Fatal(resp.Error)
	}
	pol, err := sandbox.ReadPolicy(s.policyPath())
	if err != nil {
		t.Fatal(err)
	}
	x := pol.Projects["alpha"].AllowDomains[0]
	if x.Value != "pkg.example.com" || x.ApprovedBy != "approver" || !x.ApprovedAt.Equal(now) || x.ExpiresAt == nil || !x.ExpiresAt.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("stored = %+v", x)
	}
	if y := pol.Projects["alpha"].AllowWrite[0]; y.ApprovedBy != "root" || y.ExpiresAt != nil {
		t.Fatalf("no --for must not expire: %+v", y)
	}
	if again := approve(t, s, approver, SandboxOpData{ID: r.ID}); !strings.Contains(again.Error, "already approved") {
		t.Fatalf("second approve: %+v", again)
	}

	e := pol.Effective("alpha", s.agentHome, now.Add(24*time.Hour))
	if len(e.AllowDomains) != 1 || len(e.AllowWrite) != 1 {
		t.Fatalf("before expiry = %+v", e)
	}
	e = pol.Effective("alpha", s.agentHome, now.Add(8*24*time.Hour))
	if len(e.AllowDomains) != 0 || len(e.AllowWrite) != 1 {
		t.Fatalf("after expiry = %+v", e)
	}

	f, _ := s.loadRequests()
	if got := f.find(r.ID); got.Status != StatusApproved || got.DecidedBy != "approver" || got.ExpiresAt == nil {
		t.Fatalf("stored request = %+v", got)
	}
}

func TestSandboxApproveDisableNeedsFlag(t *testing.T) {
	s := startServer(t, testConfig(t))
	r, resp := request(t, s, agent, "alpha", "t1", SandboxOpData{Kind: sandbox.KindDisableSandbox, Reason: "the toolchain cannot run in it"})
	if resp.Error != "" {
		t.Fatal(resp.Error)
	}
	if resp := approve(t, s, approver, SandboxOpData{ID: r.ID}); !strings.Contains(resp.Error, "--disable-sandbox") {
		t.Fatalf("approve without the flag: %+v", resp)
	}
	d, _ := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com"))
	if resp := approve(t, s, approver, SandboxOpData{ID: d.ID, DisableSandbox: true}); !strings.Contains(resp.Error, "--disable-sandbox given") {
		t.Fatalf("flag on a domain request: %+v", resp)
	}
	if _, err := os.Stat(s.policyPath()); !os.IsNotExist(err) {
		t.Fatalf("a refused approve wrote the policy: %v", err)
	}
	if resp := approve(t, s, approver, SandboxOpData{ID: r.ID, DisableSandbox: true, For: "1h"}); resp.Error != "" {
		t.Fatal(resp.Error)
	}
	pol, _ := sandbox.ReadPolicy(s.policyPath())
	if e := pol.Effective("alpha", s.agentHome, time.Now()); e.Enabled {
		t.Fatalf("sandbox still on: %+v", e)
	}
	if e := pol.Effective("alpha", s.agentHome, time.Now().Add(2*time.Hour)); !e.Enabled {
		t.Fatalf("disable did not expire: %+v", e)
	}
}

// The rules run again at approve time: a request the current rules
// would refuse (the store was edited, or the rules tightened since)
// cannot be approved into the policy.
func TestSandboxApproveRevalidates(t *testing.T) {
	s := startServer(t, testConfig(t))
	r, _ := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com"))
	f, _ := s.loadRequests()
	f.find(r.ID).Value = "*"
	if err := s.saveRequests(f); err != nil {
		t.Fatal(err)
	}
	if resp := approve(t, s, approver, SandboxOpData{ID: r.ID}); !strings.Contains(resp.Error, "refused") {
		t.Fatalf("approve of an invalid stored request: %+v", resp)
	}
	if _, err := os.Stat(s.policyPath()); !os.IsNotExist(err) {
		t.Fatalf("policy written: %v", err)
	}
	if resp := approve(t, s, approver, SandboxOpData{ID: r.ID, For: "forever"}); !strings.Contains(resp.Error, "--for") {
		t.Fatalf("bad --for: %+v", resp)
	}
}

func TestSandboxDeny(t *testing.T) {
	s := startServer(t, testConfig(t))
	r, _ := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com"))
	resp, _ := s.dispatch(approver, Request{Op: OpSandboxDeny, Data: opData(t, SandboxOpData{ID: r.ID, Reason: "use the mirror"})}, nil)
	if resp.Error != "" {
		t.Fatal(resp.Error)
	}
	f, _ := s.loadRequests()
	if got := f.find(r.ID); got.Status != StatusDenied || got.DecidedBy != "approver" || got.DecisionReason != "use the mirror" {
		t.Fatalf("denied = %+v", got)
	}
	if _, err := os.Stat(s.policyPath()); !os.IsNotExist(err) {
		t.Fatal("deny wrote the policy")
	}
	if resp := approve(t, s, approver, SandboxOpData{ID: r.ID}); !strings.Contains(resp.Error, "already denied") {
		t.Fatalf("approve after deny: %+v", resp)
	}
	// Once decided, the same change can be asked for again.
	if _, resp := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com")); resp.Error != "" {
		t.Fatalf("re-request after deny: %s", resp.Error)
	}
}

// Two approvers racing on one request: exactly one applies it. Many
// approvals of different requests all land in the policy.
func TestSandboxApproveConcurrent(t *testing.T) {
	s := startServer(t, testConfig(t))
	same, _ := request(t, s, agent, "alpha", "t1", domainReq("same.example.com"))
	var ids []string
	for _, h := range []string{"a", "b", "c", "d", "e", "f"} {
		r, resp := request(t, s, agent, "alpha", "t-"+h, domainReq(h+".example.com"))
		if resp.Error != "" {
			t.Fatal(resp.Error)
		}
		ids = append(ids, r.ID)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp := approve(t, s, approver, SandboxOpData{ID: same.ID}); resp.Error == "" {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp := approve(t, s, approver, SandboxOpData{ID: id, For: "1d"}); resp.Error != "" {
				t.Errorf("approve %s: %s", id, resp.Error)
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d approvals of one request succeeded", won)
	}
	pol, err := sandbox.ReadPolicy(s.policyPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := len(pol.Projects["alpha"].AllowDomains); got != 7 {
		t.Fatalf("%d domains in the policy, want 7: %+v", got, pol.Projects["alpha"].AllowDomains)
	}
}

// End to end over the socket: the broker sees the peer's uid, so the
// agent uid cannot approve its own request however it calls.
func TestSandboxRequestFlowOverSocket(t *testing.T) {
	c := testConfig(t)
	s := startServer(t, c)
	s.Now = time.Now
	r, out, err := RequestSandboxChange("alpha", "t1", domainReq("pkg.example.com"))
	if err != nil || !strings.Contains(out, "queued") || r.Status != StatusPending {
		t.Fatalf("request: %+v %q %v", r, out, err)
	}
	if _, _, err := ApproveSandboxRequest(r.ID, "7d", false); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("agent approve over the socket: %v", err)
	}
	if _, _, err := DenySandboxRequest(r.ID, ""); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("agent deny over the socket: %v", err)
	}
	pend := PendingSandboxRequests("alpha")
	if len(pend) != 1 || pend[0].ID != r.ID {
		t.Fatalf("pending = %+v", pend)
	}
	if len(PendingSandboxRequests("beta")) != 0 {
		t.Fatal("beta sees alpha's request")
	}
	e, err := SandboxPolicy("alpha")
	if err != nil || len(e.AllowDomains) != 0 {
		t.Fatalf("policy widened without approval: %+v %v", e, err)
	}
	if resp := approve(t, s, approver, SandboxOpData{ID: r.ID}); resp.Error != "" {
		t.Fatal(resp.Error)
	}
	e, err = SandboxPolicy("alpha")
	if err != nil || len(e.AllowDomains) != 1 {
		t.Fatalf("policy after approval: %+v %v", e, err)
	}
}

func TestSandboxRequestsAreAudited(t *testing.T) {
	c := testConfig(t)
	s := startServer(t, c)
	msg := Request{Op: OpSandboxRequest, Project: "alpha", Task: "t1", Data: opData(t, domainReq("pkg.example.com"))}
	reqResp, _ := s.dispatch(agent, msg, nil)
	s.audit(agent, msg, reqResp)
	var r SandboxRequest
	if err := json.Unmarshal(reqResp.Data, &r); err != nil {
		t.Fatal(err)
	}
	resp := approve(t, s, approver, SandboxOpData{ID: r.ID})
	s.audit(approver, Request{Op: OpSandboxApprove, Data: opData(t, SandboxOpData{ID: r.ID})}, resp)
	b, err := os.ReadFile(c.StateDir + "/audit.log")
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	for _, want := range []string{`"op":"sandbox-request"`, `"op":"sandbox-approve"`, `"req_id":"` + r.ID + `"`, `"change":"allow-domain pkg.example.com"`, `"approver":true`} {
		if !strings.Contains(log, want) {
			t.Errorf("audit log lacks %s:\n%s", want, log)
		}
	}
	if strings.Contains(log, dbSecret) {
		t.Fatal("audit log carries a secret")
	}
}

func TestSandboxApproverGroupConfig(t *testing.T) {
	c := testConfig(t)
	if c.ApproverGroup() != DefaultApproverGroup {
		t.Fatalf("default = %q", c.ApproverGroup())
	}
	c.SandboxApproverGroup = "spore-no-such-group-xyz"
	if _, err := NewServer(c); err == nil || !strings.Contains(err.Error(), "sandbox_approver_group") {
		t.Fatalf("missing explicit group: %v", err)
	}
	c.SandboxApproverGroup = "bad group!"
	if err := c.Validate(); err == nil {
		t.Fatal("bad group name accepted")
	}
}

func TestSandboxRequestSlugIsOneSegment(t *testing.T) {
	for _, slug := range []string{"../..", "..", ".", "a/b", "/etc", ".hidden", "a b", ""} {
		s := startServer(t, testConfig(t))
		r, resp := request(t, s, agent, "alpha", slug, domainReq("h.example.com"))
		if resp.Error != "" || r.Requester != "" {
			t.Errorf("slug %q kept as %q (%s)", slug, r.Requester, resp.Error)
		}
	}
	s := startServer(t, testConfig(t))
	if r, _ := request(t, s, agent, "alpha", "wt-task_1.2", domainReq("ok.example.com")); r.Requester != "wt-task_1.2" {
		t.Fatalf("plain slug dropped: %+v", r)
	}
}

func TestSandboxDuplicateRequesterIsTold(t *testing.T) {
	s := startServer(t, testConfig(t))
	first, _ := request(t, s, agent, "alpha", "task-1", domainReq("pkg.example.com"))
	second, resp := request(t, s, agent, "alpha", "task-2", domainReq("pkg.example.com"))
	if resp.Error != "" || second.ID != first.ID || len(second.AlsoRequesters) != 1 || second.AlsoRequesters[0] != "task-2" {
		t.Fatalf("second: %+v %+v", second, resp)
	}
	request(t, s, agent, "alpha", "task-2", domainReq("pkg.example.com"))
	f, _ := s.loadRequests()
	if got := f.find(first.ID); got.Requester != "task-1" || len(got.AlsoRequesters) != 1 {
		t.Fatalf("stored = %+v", got)
	}
}

func TestSandboxPendingRequestsExpire(t *testing.T) {
	s := startServer(t, testConfig(t))
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	r, _ := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com"))
	s.Now = func() time.Time { return now.Add(pendingMaxAge + time.Hour) }
	if resp := approve(t, s, approver, SandboxOpData{ID: r.ID}); !strings.Contains(resp.Error, "already expired") {
		t.Fatalf("approve of a stale request: %+v", resp)
	}
	if _, err := os.Stat(s.policyPath()); !os.IsNotExist(err) {
		t.Fatal("expired request wrote the policy")
	}
	if _, resp := request(t, s, agent, "alpha", "t1", domainReq("pkg.example.com")); resp.Error != "" {
		t.Fatalf("re-request after expiry: %s", resp.Error)
	}
}

func TestSandboxRequestsListScope(t *testing.T) {
	s := startServer(t, testConfig(t))
	request(t, s, agent, "alpha", "t1", domainReq("a.example.com"))
	request(t, s, agent, "beta", "t1", domainReq("b.example.com"))
	if resp, _ := s.dispatch(agent, Request{Op: OpSandboxRequests}, nil); !strings.Contains(resp.Error, "name a project") {
		t.Fatalf("agent list of every project: %+v", resp)
	}
	resp, _ := s.dispatch(agent, Request{Op: OpSandboxRequests, Project: "alpha"}, nil)
	var got []SandboxRequest
	if err := json.Unmarshal(resp.Data, &got); err != nil || len(got) != 1 || got[0].Project != "alpha" {
		t.Fatalf("alpha list = %s %v", resp.Data, err)
	}
	resp, _ = s.dispatch(approver, Request{Op: OpSandboxRequests}, nil)
	if err := json.Unmarshal(resp.Data, &got); err != nil || len(got) != 2 {
		t.Fatalf("approver list = %s %v", resp.Data, err)
	}
}
