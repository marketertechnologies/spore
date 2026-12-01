package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// PolicyVersion is the only host policy file format this binary reads.
const PolicyVersion = 1

// PolicyFileName is the host policy's name inside the secrets broker's
// state dir. Agents can neither read nor write that dir.
const PolicyFileName = "sandbox-policy.json"

// Policy is the host-side sandbox policy: the only source of a pane's
// sandbox extras. Projects are keyed by name (the main checkout's base
// name, like the broker's projects).
type Policy struct {
	Version  int                       `json:"version"`
	Projects map[string]*ProjectPolicy `json:"projects"`
}

// ProjectPolicy is one project's approved extras. Disabled, when set,
// turns the sandbox off for the project's panes; the extras then have
// no effect.
type ProjectPolicy struct {
	Disabled         *Approval `json:"disabled,omitempty"`
	AllowDomains     []Extra   `json:"allow_domains,omitempty"`
	AllowWrite       []Extra   `json:"allow_write,omitempty"`
	ExcludedCommands []Extra   `json:"excluded_commands,omitempty"`
}

// Approval records who approved a change and until when it holds.
type Approval struct {
	ApprovedBy string     `json:"approved_by"`
	ApprovedAt time.Time  `json:"approved_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

// Extra is one approved value.
type Extra struct {
	Value string `json:"value"`
	Approval
}

func (a *Approval) expired(now time.Time) bool {
	return a.ExpiresAt != nil && !now.Before(*a.ExpiresAt)
}

// Effective is what a project's panes get: the policy entry with
// expired and invalid values dropped. Problems lists what was dropped
// as invalid (or why the whole policy was ignored); a pane still
// starts, with the sandbox on.
type Effective struct {
	Enabled          bool     `json:"enabled"`
	AllowDomains     []string `json:"allow_domains,omitempty"`
	AllowWrite       []string `json:"allow_write,omitempty"`
	ExcludedCommands []string `json:"excluded_commands,omitempty"`
	Problems         []string `json:"problems,omitempty"`
}

// Floor is the bare sandbox: on, no extras.
func Floor() Effective { return Effective{Enabled: true} }

// Config returns e as a Config (Problems dropped).
func (e Effective) Config() Config {
	return Config{Enabled: e.Enabled, AllowDomains: e.AllowDomains, AllowWrite: e.AllowWrite, ExcludedCommands: e.ExcludedCommands}
}

// ReadPolicy loads the policy at p. A missing file is an empty policy.
func ReadPolicy(p string) (*Policy, error) {
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return &Policy{Version: PolicyVersion, Projects: map[string]*ProjectPolicy{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sandbox policy: %w", err)
	}
	return ParsePolicy(raw)
}

// ParsePolicy decodes a policy file. Unknown keys and versions are
// errors: a reader that guesses could widen a sandbox.
func ParsePolicy(raw []byte) (*Policy, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var pol Policy
	if err := dec.Decode(&pol); err != nil {
		return nil, fmt.Errorf("sandbox policy: %w", err)
	}
	if pol.Version != PolicyVersion {
		return nil, fmt.Errorf("sandbox policy: version %d, want %d", pol.Version, PolicyVersion)
	}
	if pol.Projects == nil {
		pol.Projects = map[string]*ProjectPolicy{}
	}
	for name, pp := range pol.Projects {
		if pp == nil {
			return nil, fmt.Errorf("sandbox policy: project %q: null entry", name)
		}
	}
	return &pol, nil
}

// WritePolicy replaces the file at p atomically (temp file plus
// rename in the same dir), mode 0640.
func WritePolicy(p string, pol *Policy) error {
	pol.Version = PolicyVersion
	b, err := json.MarshalIndent(pol, "", "  ")
	if err != nil {
		return fmt.Errorf("sandbox policy: %w", err)
	}
	b = append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return fmt.Errorf("sandbox policy: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".*")
	if err != nil {
		return fmt.Errorf("sandbox policy: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("sandbox policy: %w", err)
	}
	if err := f.Chmod(0o640); err != nil {
		f.Close()
		return fmt.Errorf("sandbox policy: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("sandbox policy: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("sandbox policy: %w", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		return fmt.Errorf("sandbox policy: %w", err)
	}
	return nil
}

// Effective resolves project's entry at now, validating every value
// against home (the agent user's home dir). A project without an entry
// gets the floor.
func (pol *Policy) Effective(project, home string, now time.Time) Effective {
	pp := pol.Projects[project]
	if pp == nil {
		return Floor()
	}
	e := Floor()
	if pp.Disabled != nil && !pp.Disabled.expired(now) {
		e.Enabled = false
	}
	pick := func(key string, xs []Extra, check func(string) error) []string {
		var out []string
		for _, x := range xs {
			if x.expired(now) {
				continue
			}
			if err := check(x.Value); err != nil {
				e.Problems = append(e.Problems, fmt.Sprintf("%s %q dropped: %v", key, x.Value, err))
				continue
			}
			out = append(out, x.Value)
		}
		return out
	}
	e.AllowDomains = pick("allow_domains", pp.AllowDomains, ValidateDomain)
	e.AllowWrite = pick("allow_write", pp.AllowWrite, func(v string) error { return ValidateWritePath(v, home) })
	e.ExcludedCommands = pick("excluded_commands", pp.ExcludedCommands, ValidateExcluded)
	return e
}

// Recheck drops any value of e that does not validate against home,
// recording each as a problem. Pane rendering runs it on what the
// broker returned, so a stand-in socket cannot widen a pane either.
func (e Effective) Recheck(home string) Effective {
	out := Effective{Enabled: e.Enabled, Problems: e.Problems}
	keep := func(key string, vs []string, check func(string) error) []string {
		var kept []string
		for _, v := range vs {
			if err := check(v); err != nil {
				out.Problems = append(out.Problems, fmt.Sprintf("%s %q dropped: %v", key, v, err))
				continue
			}
			kept = append(kept, v)
		}
		return kept
	}
	out.AllowDomains = keep("allow_domains", e.AllowDomains, ValidateDomain)
	out.AllowWrite = keep("allow_write", e.AllowWrite, func(v string) error { return ValidateWritePath(v, home) })
	out.ExcludedCommands = keep("excluded_commands", e.ExcludedCommands, ValidateExcluded)
	return out
}

// ImportRequest asks to replace a project's entry with c, as read from
// its spore.toml. Disable must be set for c.Enabled == false: turning
// the sandbox off is its own explicit operator action.
type ImportRequest struct {
	Config  Config `json:"config"`
	Disable bool   `json:"disable,omitempty"`
}

// Import replaces project's entry with req, stamped with by and now.
// Values already approved keep their original stamp. Every value is
// validated against home first; any refusal rejects the whole import.
func (pol *Policy) Import(project string, req ImportRequest, by, home string, now time.Time) error {
	if !ValidProjectName(project) {
		return fmt.Errorf("sandbox policy: bad project name %q", project)
	}
	c := req.Config
	if !c.Enabled && !req.Disable {
		return errors.New("sandbox policy: enabled = false needs --disable (turning the sandbox off is its own approval)")
	}
	if c.Enabled && req.Disable {
		return errors.New("sandbox policy: --disable given but [sandbox] enabled = true")
	}
	if errs := ValidateConfig(c, home); len(errs) > 0 {
		return fmt.Errorf("sandbox policy: refused: %s", strings.Join(errs, "; "))
	}
	old := pol.Projects[project]
	if old == nil {
		old = &ProjectPolicy{}
	}
	stamp := Approval{ApprovedBy: by, ApprovedAt: now.UTC()}
	carry := func(prev []Extra, vs []string) []Extra {
		var out []Extra
		seen := map[string]bool{}
		for _, v := range vs {
			if seen[v] {
				continue
			}
			seen[v] = true
			x := Extra{Value: v, Approval: stamp}
			for _, p := range prev {
				if p.Value == v && !p.expired(now) {
					x = p
					break
				}
			}
			out = append(out, x)
		}
		return out
	}
	pp := &ProjectPolicy{
		AllowDomains:     carry(old.AllowDomains, c.AllowDomains),
		AllowWrite:       carry(old.AllowWrite, c.AllowWrite),
		ExcludedCommands: carry(old.ExcludedCommands, c.ExcludedCommands),
	}
	if !c.Enabled {
		if old.Disabled != nil && !old.Disabled.expired(now) {
			pp.Disabled = old.Disabled
		} else {
			s := stamp
			pp.Disabled = &s
		}
	}
	if pol.Projects == nil {
		pol.Projects = map[string]*ProjectPolicy{}
	}
	pol.Projects[project] = pp
	return nil
}

var projectNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidProjectName rejects names that could not be a checkout's base
// name.
func ValidProjectName(s string) bool {
	return projectNameRE.MatchString(s) && s != "." && s != ".."
}

// ValidateConfig returns one message per value of c the policy would
// refuse.
func ValidateConfig(c Config, home string) []string {
	var errs []string
	for _, d := range c.AllowDomains {
		if err := ValidateDomain(d); err != nil {
			errs = append(errs, fmt.Sprintf("allow_domains %q: %v", d, err))
		}
	}
	for _, w := range c.AllowWrite {
		if err := ValidateWritePath(w, home); err != nil {
			errs = append(errs, fmt.Sprintf("allow_write %q: %v", w, err))
		}
	}
	for _, x := range c.ExcludedCommands {
		if err := ValidateExcluded(x); err != nil {
			errs = append(errs, fmt.Sprintf("excluded_commands %q: %v", x, err))
		}
	}
	return errs
}

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// sharedSuffixes are hosts under which strangers register names or
// buckets, so "*." in front of one (or of a name under one) lets the
// sandbox reach any tenant. A floor, not the public suffix list.
var sharedSuffixes = []string{
	"github.io", "githubusercontent.com", "gitlab.io", "bitbucket.io", "amazonaws.com",
	"cloudfront.net", "vercel.app", "now.sh", "netlify.app", "herokuapp.com", "pages.dev",
	"workers.dev", "appspot.com", "web.app", "firebaseapp.com", "azurewebsites.net",
	"azureedge.net", "blob.core.windows.net", "googleusercontent.com", "storage.googleapis.com",
	"r2.dev", "onrender.com", "fly.dev", "glitch.me", "repl.co", "replit.app", "ngrok.io",
	"ngrok-free.app", "trycloudflare.com", "surge.sh", "render.com", "railway.app",
	"digitaloceanspaces.com", "backblazeb2.com", "supabase.co", "s3.amazonaws.com",
}

var ccSecondLevel = map[string]bool{
	"co": true, "com": true, "org": true, "net": true, "gov": true, "edu": true, "ac": true,
	"or": true, "ne": true, "go": true, "gob": true, "mil": true, "nom": true, "ltd": true, "plc": true,
}

// publicSuffixLike reports whether a wildcard over host would span
// unrelated parties: a country-code second level ("co.uk") or a shared
// hosting suffix.
func publicSuffixLike(host string) bool {
	labels := strings.Split(host, ".")
	if n := len(labels); n == 2 && len(labels[1]) == 2 && ccSecondLevel[labels[0]] {
		return true
	}
	for _, s := range sharedSuffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}

// ValidateDomain accepts a hostname with at least two labels, or
// "*." in front of one; a bare "*", a wildcard TLD ("*.com") and a
// single label ("com", "localhost") are refused, and so is "*." over a
// country-code second level or a shared hosting suffix.
func ValidateDomain(d string) error {
	host := strings.TrimPrefix(d, "*.")
	if host == "" || strings.ContainsAny(host, "*?") {
		return errors.New("wildcard domain")
	}
	if host != strings.ToLower(host) {
		return errors.New("not lower case")
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return errors.New("bare TLD or single label")
	}
	for _, l := range labels {
		if !labelRE.MatchString(l) {
			return fmt.Errorf("bad label %q", l)
		}
	}
	if host != d && publicSuffixLike(host) {
		return errors.New("wildcard over a public or shared hosting suffix")
	}
	return nil
}

// launchers are programs that can run an arbitrary command or
// project-controlled code, so excluding them from the sandbox excludes
// everything. The list is a floor, not a proof: every exclusion is a
// hole. Globs are path.Match patterns on the program's base name, so a
// renamed or copied binary is not caught and the list misses programs
// that can be made to run code (curl -K, tar and zip hooks, pagers).
var launchers = []string{
	"sh", "bash", "dash", "zsh", "ksh", "mksh", "ash", "csh", "tcsh", "fish", "busybox",
	"env", "sudo", "doas", "su", "runuser", "pkexec", "nohup", "setsid", "timeout", "nice",
	"ionice", "stdbuf", "time", "chroot", "unshare", "nsenter", "xargs", "exec", "eval",
	"command", "builtin", "source", ".", "flock", "watch", "parallel", "find",
	"python", "python[0-9]*", "pypy*", "ipython*", "node", "nodejs", "deno", "bun", "npx",
	"perl", "perl[0-9]*", "ruby", "ruby[0-9]*", "irb", "php", "php[0-9]*", "lua*", "tclsh*",
	"wish*", "pwsh", "awk", "gawk", "mawk", "nawk", "expect", "script", "gdb", "strace",
	"ltrace", "nix", "nix-shell", "nix-build", "nix-instantiate", "nix-env", "direnv",
	"docker", "podman", "ssh", "tmux", "screen", "systemd-run", "bwrap", "make", "just",
	"npm", "yarn", "pnpm", "go", "cargo", "bundle", "rake", "git", "sed", "tar", "rsync",
	"vi", "vim", "nvim", "emacs", "ex", "view", "ed", "less", "more", "man", "gh", "java",
	"gcc", "g++", "cc", "c++", "ld", "ld.so", "ld-linux*", "zip",
}

// ValidateExcluded refuses an excludedCommands pattern whose program
// is a wildcard, an env assignment or a shell, interpreter or other
// launcher.
func ValidateExcluded(x string) error {
	fields := strings.Fields(x)
	if len(fields) == 0 {
		return errors.New("empty pattern")
	}
	prog := fields[0]
	if strings.ContainsAny(prog, "*?[") {
		return errors.New("wildcard program")
	}
	if strings.Contains(prog, "=") {
		return errors.New("leading env assignment")
	}
	base := path.Base(prog)
	for _, pat := range launchers {
		if ok, _ := path.Match(pat, base); ok {
			return fmt.Errorf("%s runs arbitrary commands", base)
		}
	}
	return nil
}

// protectedPaths may not be writable from the sandbox: code an
// unsandboxed process runs later, credentials, and the dirs that hold
// spore's own guardrails. "~/" is the agent user's home; "*" matches
// one path segment. An allow_write entry is refused when it is one of
// these, lies under one, or contains one.
var protectedPaths = []string{
	"~/.ssh", "~/.gnupg", "~/.netrc", "~/.git-credentials", "~/.aws", "~/.kube", "~/.docker",
	"~/.claude", "~/.claude.json",
	"~/.config/spore", "~/.config/systemd", "~/.config/environment.d", "~/.config/git",
	"~/.config/tmux", "~/.config/direnv", "~/.config/fish", "~/.config/husky", "~/.config/nix",
	"~/.config/gh", "~/.config/autostart",
	"~/.local/share/systemd", "~/.local/bin",
	"~/.local/state/spore/*/github.toml", "~/.local/state/spore/*/github-token.json",
	"~/.bashrc", "~/.bash_profile", "~/.bash_login", "~/.bash_logout", "~/.profile",
	"~/.zshrc", "~/.zshenv", "~/.zprofile", "~/.zlogin", "~/.tmux.conf", "~/.gitconfig",
	"~/.huskyrc", "~/.npmrc", "~/.yarnrc", "~/.yarnrc.yml", "~/.envrc",
	"/etc", "/run", "/nix", "/boot", "/usr", "/bin", "/sbin", "/lib", "/lib64",
	"/var/lib/spore-secrets", "/var/lib/spore-fleet",
}

// ValidateWritePath accepts an absolute or "~/" path with no glob,
// no ".." and no overlap with protectedPaths.
func ValidateWritePath(w, home string) error {
	if home == "" {
		return errors.New("agent home unknown, cannot check the protected paths")
	}
	if strings.ContainsAny(w, "*?[") {
		return errors.New("glob (the sandbox drops write globs on Linux)")
	}
	var abs string
	switch {
	case w == "~" || strings.HasPrefix(w, "~/"):
		abs = home + w[1:]
	case strings.HasPrefix(w, "/"):
		abs = w
	default:
		return errors.New("not an absolute or ~/ path")
	}
	for _, seg := range strings.Split(abs, "/") {
		if seg == ".." {
			return errors.New(`".." segment`)
		}
	}
	abs = filepath.Clean(abs)
	for _, p := range protectedPaths {
		pa := p
		if strings.HasPrefix(p, "~/") {
			pa = home + p[1:]
		}
		if overlaps(abs, pa) {
			return fmt.Errorf("overlaps protected %s", p)
		}
	}
	return nil
}

// overlaps reports whether a and the pattern p (segments may be "*")
// are equal or one is an ancestor of the other.
func overlaps(a, p string) bool {
	as := splitPath(a)
	ps := splitPath(p)
	n := min(len(as), len(ps))
	for i := 0; i < n; i++ {
		if ps[i] != "*" && ps[i] != as[i] {
			return false
		}
	}
	return true
}

func splitPath(p string) []string {
	p = strings.Trim(filepath.Clean(p), "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// Differences lists how c (a spore.toml [sandbox] section) differs
// from e (the host policy's effective entry), "" when they match.
func Differences(c Config, e Effective) []string {
	var out []string
	if c.Enabled != e.Enabled {
		out = append(out, fmt.Sprintf("enabled: spore.toml %v, host %v", c.Enabled, e.Enabled))
	}
	cmp := func(key string, a, b []string) {
		if !sameSet(a, b) {
			out = append(out, fmt.Sprintf("%s: spore.toml %s, host %s", key, list(a), list(b)))
		}
	}
	cmp("allow_domains", c.AllowDomains, e.AllowDomains)
	cmp("allow_write", c.AllowWrite, e.AllowWrite)
	cmp("excluded_commands", c.ExcludedCommands, e.ExcludedCommands)
	return out
}

func sameSet(a, b []string) bool {
	x := slices.Compact(slices.Sorted(slices.Values(a)))
	y := slices.Compact(slices.Sorted(slices.Values(b)))
	return slices.Equal(x, y)
}

func list(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	s := append([]string(nil), v...)
	sort.Strings(s)
	return "[" + strings.Join(s, ", ") + "]"
}
