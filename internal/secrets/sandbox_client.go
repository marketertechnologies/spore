package secrets

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// PolicyBrokerAvailable reports whether the broker socket the sandbox
// ops use exists.
func PolicyBrokerAvailable() bool {
	fi, err := os.Stat(policySocket())
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

func sandboxCall(req Request, d SandboxOpData) (Response, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return Response{}, err
	}
	req.Data = b
	resp, _, err := callSocket(policySocket(), req, nil, 30*time.Second)
	return resp, err
}

func decodeRequest(resp Response) (SandboxRequest, error) {
	var r SandboxRequest
	if err := json.Unmarshal(resp.Data, &r); err != nil {
		return r, fmt.Errorf("secrets broker: sandbox request reply: %w", err)
	}
	return r, nil
}

// RequestSandboxChange queues one change for operator approval. The
// project and task are the caller's claim (see Claim); the broker
// refuses a change the policy would never hold.
func RequestSandboxChange(project, task string, d SandboxOpData) (SandboxRequest, string, error) {
	req := Request{Op: OpSandboxRequest, Project: project, Task: task}
	Claim(&req)
	resp, err := sandboxCall(req, d)
	if err != nil {
		return SandboxRequest{}, "", err
	}
	r, err := decodeRequest(resp)
	return r, resp.Stdout, err
}

// SandboxRequests lists project's stored requests (every project's
// when empty).
func SandboxRequests(project string) ([]SandboxRequest, error) {
	resp, _, err := callSocket(policySocket(), Request{Op: OpSandboxRequests, Project: project}, nil, 5*time.Second)
	if err != nil {
		return nil, err
	}
	var out []SandboxRequest
	if err := json.Unmarshal(resp.Data, &out); err != nil {
		return nil, fmt.Errorf("secrets broker: sandbox requests reply: %w", err)
	}
	return out, nil
}

// ApproveSandboxRequest approves request id; only root or the
// approver group succeed.
func ApproveSandboxRequest(id, span string, disable bool) (SandboxRequest, string, error) {
	resp, err := sandboxCall(Request{Op: OpSandboxApprove}, SandboxOpData{ID: id, For: span, DisableSandbox: disable})
	if err != nil {
		return SandboxRequest{}, "", err
	}
	r, err := decodeRequest(resp)
	return r, resp.Stdout, err
}

// DenySandboxRequest denies request id; only root or the approver
// group succeed.
func DenySandboxRequest(id, reason string) (SandboxRequest, string, error) {
	resp, err := sandboxCall(Request{Op: OpSandboxDeny}, SandboxOpData{ID: id, Reason: reason})
	if err != nil {
		return SandboxRequest{}, "", err
	}
	r, err := decodeRequest(resp)
	return r, resp.Stdout, err
}

// SandboxRequestsIfAvailable is SandboxRequests that reports false
// when no broker listens or it cannot answer.
func SandboxRequestsIfAvailable(project string) ([]SandboxRequest, bool) {
	if !PolicyBrokerAvailable() {
		return nil, false
	}
	all, err := SandboxRequests(project)
	return all, err == nil
}

// PendingSandboxRequests is SandboxRequests narrowed to undecided
// ones; a missing broker yields none.
func PendingSandboxRequests(project string) []SandboxRequest {
	all, _ := SandboxRequestsIfAvailable(project)
	var out []SandboxRequest
	for _, r := range all {
		if r.Status == StatusPending {
			out = append(out, r)
		}
	}
	return out
}
