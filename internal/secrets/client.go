package secrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/versality/spore/internal/ghapp"
	"github.com/versality/spore/internal/redact"
	"github.com/versality/spore/internal/task"
)

// Claim fills req.Project and req.Task from the caller's spore
// environment: SPORE_PROJECT_ROOT (else the cwd repo) and
// SPORE_TASK_SLUG. An explicit project wins.
func Claim(req *Request) {
	if req.Project == "" {
		if root, err := task.MainRepoRoot(os.Getenv("SPORE_PROJECT_ROOT")); err == nil {
			if name, err := task.ProjectName(root); err == nil {
				req.Project = name
			}
		}
	}
	if req.Task == "" {
		req.Task = os.Getenv("SPORE_TASK_SLUG")
	}
}

// GH runs one gh call through the broker as project's App and returns
// stdout and what the broker redacted from the posted text. A
// non-zero exit is an error carrying stderr.
func GH(project, stdin string, args []string, timeout time.Duration) (string, []redact.Hit, error) {
	resp, _, err := Call(Request{Op: OpGH, Project: project, Args: args, Stdin: stdin}, nil, timeout)
	if err != nil {
		return "", nil, err
	}
	if resp.Exit != 0 {
		return "", resp.Redactions, &ExitError{Code: resp.Exit, Stderr: strings.TrimSpace(resp.Stderr)}
	}
	if resp.Truncated {
		return "", resp.Redactions, fmt.Errorf("gh %s: output over the broker's %d byte cap", strings.Join(args[:min(2, len(args))], " "), maxOutput)
	}
	return strings.TrimSpace(resp.Stdout), resp.Redactions, nil
}

// ExitError is a command the broker ran that exited non-zero.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// Push sends branch at sha from the repo at dir to origin through the
// broker. A thin bundle goes first; if the broker lacks its base, the
// whole branch follows.
func Push(project, dir, branch, sha, lease string, timeout time.Duration) error {
	tmp, err := os.MkdirTemp("", "spore-push-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	ref := "refs/heads/" + branch
	thin := filepath.Join(tmp, "thin.bundle")
	full := filepath.Join(tmp, "full.bundle")
	send := func(path string) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		req := Request{Op: OpPush, Project: project, Branch: branch, SHA: sha, Lease: lease, PayloadSize: int64(len(b))}
		_, _, err = Call(req, bytes.NewReader(b), timeout)
		return err
	}
	if bundle(dir, thin, ref, "--not", "--remotes=origin") == nil {
		err := send(thin)
		var be *BrokerError
		if err == nil || !errors.As(err, &be) || !be.NeedFull {
			return err
		}
	}
	if err := bundle(dir, full, ref); err != nil {
		return err
	}
	return send(full)
}

func bundle(dir, out string, revs ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir, "bundle", "create", "--quiet", out}, revs...)...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git bundle: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// Fetch updates refs/remotes/origin/<branch> in the repo at dir from
// origin through the broker.
func Fetch(project, dir, branch string, timeout time.Duration) error {
	ref := "refs/remotes/origin/" + branch
	have := ""
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", ref).Output(); err == nil {
		have = strings.TrimSpace(string(out))
	}
	bundle, err := fetchBundle(project, branch, have, timeout)
	if err != nil || bundle == nil {
		return err
	}
	retry := have != "" && Incomplete(dir)
	err = importBundle(dir, ref, bundle, !retry)
	if err == nil || !retry {
		return err
	}
	// The bundle leaned on an object this repo lacks. With no Have the
	// broker sends one that carries the branch's whole history.
	if bundle, err = fetchBundle(project, branch, "", timeout); err != nil {
		return err
	}
	return importBundle(dir, ref, bundle, true)
}

// fetchBundle asks for origin's branch, thin against have. A nil bundle
// with no error means have is already the tip.
func fetchBundle(project, branch, have string, timeout time.Duration) ([]byte, error) {
	resp, body, err := Call(Request{Op: OpFetch, Project: project, Branch: branch, Have: have}, nil, timeout)
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		return body, nil
	}
	var d struct{ SHA string }
	if json.Unmarshal(resp.Data, &d) == nil && have != "" && d.SHA == have {
		return nil, nil
	}
	return nil, fmt.Errorf("secrets broker: fetch returned no bundle")
}

// importBundle stores bundle's objects in the repo at dir and points
// ref at the tip the bundle names for it. keep leaves a bundle that does
// not unbundle on disk, so the command the error names can be rerun.
func importBundle(dir, ref string, bundle []byte, keep bool) error {
	tmp, err := os.CreateTemp("", "spore-fetch-*.bundle")
	if err != nil {
		return err
	}
	remove := true
	defer func() {
		if remove {
			os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(bundle); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	// Not `git fetch <bundle>`: that reads the repo's fetch.* and
	// submodule settings and can run programs they name.
	out, err := gitNoHooks(dir, "bundle", "unbundle", tmp.Name())
	if err != nil {
		remove = !keep
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		if tip, name, ok := strings.Cut(line, " "); ok && name == ref {
			return SetRef(dir, ref, tip)
		}
	}
	return fmt.Errorf("secrets broker: fetch bundle lacks %s", ref)
}

// Incomplete reports a partial or shallow repo at dir, which can lack
// objects that its refs imply it has.
func Incomplete(dir string) bool {
	if exec.Command("git", "-C", dir, "config", "--get-regexp", `^(extensions\.partialclone|remote\..*\.promisor)$`).Run() == nil {
		return true
	}
	out, _ := exec.Command("git", "-C", dir, "rev-parse", "--is-shallow-repository").Output()
	return strings.TrimSpace(string(out)) == "true"
}

// HooksOff returns env plus git config that keeps every hook of the
// repo at dir from running. Config hooks ignore core.hooksPath. The
// event switch covers them from git 2.55; on 2.54 each one has to be
// named. All of it goes in the environment because -c splits at the
// first "=", which a hook name may hold.
func HooksOff(dir string, env []string) ([]string, error) {
	cmd := exec.Command("git", "-C", dir, "config", "-z", "--name-only", "--get-regexp", `^hook\..*\.(command|event)$`)
	cmd.Env = env
	out, err := cmd.Output()
	var exit *exec.ExitError
	// Exit 1 is git's "no such key".
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return nil, fmt.Errorf("list the hooks of %s: %w", dir, err)
	}
	off := [][2]string{{"core.hooksPath", os.DevNull}, {"hook.reference-transaction.enabled", "false"}}
	for _, key := range strings.Split(string(out), "\x00") {
		if i := strings.LastIndex(key, "."); i > len("hook.") {
			off = append(off, [2]string{key[:i] + ".enabled", "false"})
		}
	}
	return ghapp.AddConfig(env, off...), nil
}

// SetRef points ref in the repo at dir at sha. spore gh runs outside
// the agent sandbox, so no hook of the repo may run, and --no-deref
// keeps a symref from carrying the write to another ref.
func SetRef(dir, ref, sha string) error {
	_, err := gitNoHooks(dir, "update-ref", "--no-deref", ref, sha)
	return err
}

// gitNoHooks runs one local git command in dir with hooks off and no
// lazy fetch, which would contact a remote the repo's config names.
// git's stderr is not returned, as it can quote the repo's files.
func gitNoHooks(dir string, args ...string) (string, error) {
	env, err := HooksOff(dir, append(os.Environ(), "GIT_NO_LAZY_FETCH=1"))
	if err != nil {
		return "", err
	}
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (git's message is withheld, as it can quote the repo's files; run that command in %s to see it)", strings.Join(args, " "), err, dir)
	}
	return strings.TrimSpace(out.String()), nil
}

// GHRaw runs one gh call through the broker and returns its response
// unchanged (stdout, stderr and exit), for callers that relay gh's own
// output. A refusal is a *BrokerError.
func GHRaw(project, stdin string, args []string, timeout time.Duration) (Response, error) {
	resp, _, err := Call(Request{Op: OpGH, Project: project, Args: args, Stdin: stdin}, nil, timeout)
	return resp, err
}

// ResolvePush checks branch and lease for a push of the local branch
// in the repo at dir and returns the branch tip and the lease as full
// commit ids. A branch spelled as a force refspec (+x) or an option is
// refused; a rewrite must name the commit it replaces.
func ResolvePush(dir, branch, lease string) (sha, leaseSHA string, err error) {
	if branch == "" || strings.HasPrefix(branch, "+") || strings.HasPrefix(branch, "-") || strings.Contains(branch, ":") {
		return "", "", fmt.Errorf("bad branch %q: name a local branch (no +, leading -, or refspec)", branch)
	}
	if err := exec.Command("git", "check-ref-format", "--branch", branch).Run(); err != nil {
		return "", "", fmt.Errorf("bad branch %q: not a valid branch name", branch)
	}
	rev := func(r string) (string, error) {
		out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", r+"^{commit}").Output()
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	if sha, err = rev("refs/heads/" + branch); err != nil {
		return "", "", fmt.Errorf("no local branch %q in %s", branch, dir)
	}
	if lease != "" {
		if strings.HasPrefix(lease, "-") {
			return "", "", fmt.Errorf("--force-with-lease %q: want a commit", lease)
		}
		if leaseSHA, err = rev(lease); err != nil {
			if !shaRE.MatchString(lease) {
				return "", "", fmt.Errorf("--force-with-lease %q: not a commit in %s; pass the full sha origin's branch is at", lease, dir)
			}
			leaseSHA = lease
		}
	}
	return sha, leaseSHA, nil
}
