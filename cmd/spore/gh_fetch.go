package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/versality/spore/internal/ghapp"
	"github.com/versality/spore/internal/secrets"
	"github.com/versality/spore/internal/task"
)

const ghFetchUsage = "usage: spore gh fetch <branch> [<branch>...]"

func runGHFetch(args []string) (int, error) {
	if len(args) == 0 {
		return 2, errors.New(ghFetchUsage)
	}
	for _, b := range args {
		if !plainBranch(b) {
			return 2, fmt.Errorf("bad branch %q: name a branch on origin; %s", b, ghFetchUsage)
		}
	}
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return 0, fmt.Errorf("not inside a git repo")
	}
	dir := strings.TrimSpace(string(out))
	var fetch func(branch string) error
	if secrets.Available() {
		root, err := ghProjectRoot()
		if err != nil {
			return 0, err
		}
		if dirRoot, err := task.MainRepoRoot(dir); err != nil || !sameDir(dirRoot, root) {
			return 0, fmt.Errorf("the cwd repo %s is not the project %s ($SPORE_PROJECT_ROOT): the broker fetches that project's repo", dir, root)
		}
		name, err := task.ProjectName(root)
		if err != nil {
			return 0, err
		}
		fetch = func(b string) error { return secrets.Fetch(name, dir, b, ghBrokerTimeout) }
	} else {
		app, cleanup, err := appFetcher(dir)
		if err != nil {
			return 0, err
		}
		defer cleanup()
		fetch = app
	}
	// One branch at a time, so a missing one keeps those before it.
	for _, b := range args {
		if err := fetch(b); err != nil {
			return 0, fmt.Errorf("fetch %s: %w", b, err)
		}
		sha, _ := exec.Command("git", "-C", dir, "rev-parse", "--short=12", "refs/remotes/origin/"+b).Output()
		fmt.Printf("origin/%s at %s\n", b, strings.TrimSpace(string(sha)))
	}
	return 0, nil
}

// plainBranch reports whether b is a branch name as written. git
// --branch refuses HEAD, options and refspecs, and expands @{-N} into
// some other name.
func plainBranch(b string) bool {
	out, err := exec.Command("git", "check-ref-format", "--branch", b).Output()
	return err == nil && strings.TrimSpace(string(out)) == b && !strings.HasPrefix(b, "+")
}

// fetchTmpRoot holds the throwaway fetch repo. Not $TMPDIR: the caller
// sets that, and it can be writable from inside the sandbox, where the
// repo's config could then be rewritten. A var for tests.
var fetchTmpRoot = "/tmp"

// appFetcher is the fetch without a broker. git talks to origin from a
// throwaway bare repo that writes into dir's object store, so neither
// dir's config nor its hooks, which an agent may write, are in play
// while the App token is in the environment. The token goes only to an
// https origin on the app's own host.
func appFetcher(dir string) (func(branch string) error, func(), error) {
	// First: on a broker host with the socket down, that is the fault.
	if err := ghapp.CheckBrokerHost(); err != nil {
		return nil, nil, err
	}
	read := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	raw, err := read("config", "--get", "remote.origin.url")
	if err != nil {
		return nil, nil, fmt.Errorf("no origin remote in %s", dir)
	}
	if err := ghapp.CheckHTTPSRemote(raw); err != nil {
		return nil, nil, err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("origin url: %w", err)
	}
	// Rebuilt, so git sees the host that was checked and no userinfo.
	origin := (&url.URL{Scheme: "https", Host: u.Host, Path: u.Path}).String()
	root, err := ghProjectRoot()
	if err != nil {
		return nil, nil, err
	}
	base, err := ownRepoEnv(os.Environ())
	if err != nil {
		return nil, nil, err
	}
	env, err := ghapp.FetchEnv(context.Background(), root, origin, base)
	switch {
	case errors.Is(err, task.ErrNoFetchAuth):
		return nil, nil, fmt.Errorf("no GitHub App credentials for %s: set them up (spore gh config), and origin must be on the app's host", origin)
	case err != nil && os.Getenv("SANDBOX_RUNTIME") == "1":
		return nil, nil, fmt.Errorf("%w\n%s", err, errSandboxedKey)
	case err != nil:
		return nil, nil, err
	}
	objects, err := read("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, nil, fmt.Errorf("object store of %s: %w", dir, err)
	}
	shallow, err := read("rev-parse", "--path-format=absolute", "--git-path", "shallow")
	if err != nil {
		return nil, nil, fmt.Errorf("shallow file of %s: %w", dir, err)
	}
	tmp, err := os.MkdirTemp(fetchTmpRoot, "spore-gh-fetch-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	if err := initFetchRepo(base, tmp, origin, shallow, secrets.Incomplete(dir)); err != nil {
		cleanup()
		return nil, nil, err
	}
	// LC_ALL=C: originSays reads git's English.
	env, err = secrets.HooksOff(tmp, append(env, "GIT_DIR="+tmp, "GIT_OBJECT_DIRECTORY="+objects, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"))
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	run := func(stdin string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), ghBrokerTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env, cmd.WaitDelay = env, 2*time.Second
		cmd.Stdin = strings.NewReader(stdin)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			said := originSays(errb.String())
			if said == "" {
				said = "git's own message is withheld, as it can quote the repo's files"
			}
			return "", fmt.Errorf("git %s: %v: %s", args[0], err, said)
		}
		return strings.TrimSpace(out.String()), nil
	}
	// The tips origin is known to have, so only new objects travel. A
	// failure here only makes the fetch larger.
	if haves, err := read("for-each-ref", "--format=create %(refname) %(objectname)", "refs/remotes/origin"); err == nil && haves != "" {
		_, _ = run(haves+"\n", "update-ref", "--stdin")
	}
	fetch := func(b string) error {
		ref := "refs/remotes/origin/" + b
		if _, err := run("", "fetch", "--quiet", "--no-tags", "--no-auto-maintenance", "--no-recurse-submodules", "origin", "+refs/heads/"+b+":"+ref); err != nil {
			return err
		}
		sha, err := run("", "rev-parse", "--verify", ref)
		if err != nil {
			return err
		}
		return secrets.SetRef(dir, ref, sha)
	}
	return fetch, cleanup, nil
}

// originSaysRE matches the git stderr lines that report on origin. git
// reads dir's object store, so other lines can quote its files.
var originSaysRE = regexp.MustCompile(`^(remote: |error: RPC failed|fatal: (couldn't find remote ref|unable to access|Authentication failed|repository '|could not read (Username|Password)))`)

func originSays(stderr string) string {
	var said []string
	for _, line := range strings.Split(stderr, "\n") {
		if originSaysRE.MatchString(line) {
			said = append(said, line)
		}
	}
	return strings.Join(said, "\n")
}

const maxShallow = 4 << 20

var shallowRE = regexp.MustCompile(`\A(?:(?:[0-9a-f]{40}|[0-9a-f]{64})\n)*\z`)

// readShallow reads the shallow file at path, nil when there is none.
// The agent can write it and this process runs outside the sandbox, so
// only a plain file of object ids is taken, and no error quotes it.
func readShallow(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("shallow file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("shallow file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("shallow file %s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxShallow+1))
	if err != nil {
		return nil, fmt.Errorf("shallow file: %w", err)
	}
	if len(b) > maxShallow || !shallowRE.Match(b) {
		return nil, fmt.Errorf("shallow file %s: not a list of object ids", path)
	}
	return b, nil
}

// ownRepoEnv is env without the variables that tell git where a repo
// is. git exports some to hooks, and they outrank -C and the throwaway
// repo's own files. Config passed in the environment stays.
func ownRepoEnv(env []string) ([]string, error) {
	out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		return nil, fmt.Errorf("git rev-parse --local-env-vars: %w", err)
	}
	drop := slices.DeleteFunc(strings.Fields(string(out)), func(name string) bool {
		return name == "GIT_CONFIG_COUNT" || name == "GIT_CONFIG_PARAMETERS"
	})
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name)
	}), nil
}

// initFetchRepo makes the throwaway repo at tmp that fetches origin. It
// takes over dir's shallow boundary. For an incomplete dir, origin is a
// promisor here, so git can get a delta base that dir lacks, with the
// App token and this repo's config.
func initFetchRepo(env []string, tmp, origin, shallow string, incomplete bool) error {
	run := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[0], err, out)
		}
		return nil
	}
	if err := run("init", "--quiet", "--bare", tmp); err != nil {
		return err
	}
	b, err := readShallow(shallow)
	if err != nil {
		return err
	}
	if b != nil {
		if err := os.WriteFile(filepath.Join(tmp, "shallow"), b, 0o600); err != nil {
			return err
		}
	}
	// No auto maintenance in any git started here: it would prune dir's
	// objects, which this repo's refs do not reach.
	config := [][2]string{{"remote.origin.url", origin}, {"gc.auto", "0"}, {"maintenance.auto", "false"}}
	if incomplete {
		config = append(config,
			[2]string{"core.repositoryformatversion", "1"},
			[2]string{"extensions.partialClone", "origin"},
			[2]string{"remote.origin.promisor", "true"})
	}
	for _, kv := range config {
		if err := run("config", "--file", filepath.Join(tmp, "config"), kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}
