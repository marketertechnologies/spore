// Package notify sends the operator one short ntfy text when spore
// needs them or finishes something: one pass over signals already on
// disk, one way only. See docs/alerts.md.
package notify

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/versality/spore/internal/sporetoml"
)

// Alert kinds, as listed in the settings file.
const (
	KindLogin       = "login"
	KindLoginExpiry = "login-expiry"
	KindUsageLimit  = "usage-limit"
	KindFinished    = "finished"
	KindNeedsYou    = "needs-you"
)

var allKinds = []string{KindLogin, KindLoginExpiry, KindUsageLimit, KindFinished, KindNeedsYou}

// Config is ~/.config/spore/presence/notify.toml. Every value but
// Kinds is private: it never goes into an error, a log or the record.
type Config struct {
	URL   string
	Topic string
	Token string
	Kinds map[string]bool
}

var (
	// ErrNotConfigured is a host with no settings file.
	ErrNotConfigured = errors.New("not configured")
	// ErrMasked is a shell that cannot see the settings, so whether
	// they exist is unknown.
	ErrMasked = errors.New("the settings under ~/.config/spore are not readable from here (sandboxed shell?); run this outside the sandbox")
)

// mountInfoPath is a seam for tests.
var mountInfoPath = "/proc/self/mountinfo"

var (
	topicRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	tokenRE = regexp.MustCompile(`^[!-~]{1,512}$`)
)

// LoadConfig reads the settings file under the home directory.
func LoadConfig() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return Config{}, errors.New("no home directory")
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	spore := filepath.Join(home, ".config", "spore")
	path := filepath.Join(spore, "presence", "notify.toml")

	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if mountedOver(spore, filepath.Dir(path), path) {
			return Config{}, ErrMasked
		}
		return Config{}, ErrNotConfigured
	case errors.Is(err, fs.ErrPermission):
		return Config{}, ErrMasked
	case err != nil:
		return Config{}, errors.New("settings file notify.toml: cannot stat")
	case !fi.Mode().IsRegular():
		return Config{}, ErrMasked
	case fi.Mode().Perm()&0o077 != 0:
		return Config{}, fmt.Errorf("settings file notify.toml is mode %04o: refusing to use it until it is 0600", fi.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrPermission) {
		return Config{}, ErrMasked
	}
	if err != nil {
		return Config{}, errors.New("settings file notify.toml: cannot read")
	}
	return parseConfig(string(b))
}

// mountedOver reports whether the sandbox mounted something over one
// of paths: an empty tmpfs over a denied directory, /dev/null over a
// denied file.
func mountedOver(paths ...string) bool {
	b, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return false
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(b), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		f := strings.Fields(before)
		if !ok || len(f) < 5 {
			continue
		}
		root, point := f[3], unescape.Replace(f[4])
		fstype, _, _ := strings.Cut(after, " ")
		if fstype != "tmpfs" && root != "/null" {
			continue
		}
		for _, p := range paths {
			if point == p {
				return true
			}
		}
	}
	return false
}

// parseConfig names only line numbers and key names it knows in its
// errors: any part of a line may hold the URL, topic or token.
func parseConfig(content string) (Config, error) {
	bad := func(format string, args ...any) (Config, error) {
		return Config{}, fmt.Errorf("settings file notify.toml: "+format, args...)
	}
	for i, line := range strings.Split(content, "\n") {
		if l := strings.TrimSpace(sporetoml.StripComment(line)); l != "" && strings.IndexByte(l, '=') <= 0 {
			return bad("line %d: want key = value (no sections)", i+1)
		}
	}
	entries, err := sporetoml.ParseSection(content, "")
	if err != nil {
		return bad("cannot parse")
	}
	var c Config
	for _, e := range entries {
		switch e.Key {
		case "url":
			c.URL = e.Value
		case "topic":
			c.Topic = e.Value
		case "token":
			c.Token = e.Value
		case "kinds":
			list, err := e.Strings()
			if err != nil {
				return bad("line %d: kinds: want a one-line array of strings", e.Line)
			}
			c.Kinds = map[string]bool{}
			for _, k := range list {
				if !knownKind(k) {
					return bad("line %d: kinds: unknown kind (want %s)", e.Line, strings.Join(allKinds, ", "))
				}
				c.Kinds[k] = true
			}
		default:
			return bad("line %d: unknown key (want url, topic, token, kinds)", e.Line)
		}
	}
	if err := checkURL(c.URL); err != nil {
		return bad("%w", err)
	}
	if !topicRE.MatchString(c.Topic) {
		return bad("topic: want 1-64 letters, digits, - or _")
	}
	if c.Token != "" && !tokenRE.MatchString(c.Token) {
		return bad("token: want printable ASCII without spaces")
	}
	return c, nil
}

func knownKind(k string) bool {
	for _, a := range allKinds {
		if a == k {
			return true
		}
	}
	return false
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("url: want the ntfy base URL, such as https://<host>")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("url: no user info, query or fragment (use token for authentication)")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return errors.New("url: https is required (http only for loopback)")
}

// Enabled reports whether kind is sent; with no kinds key every kind is.
func (c Config) Enabled(kind string) bool {
	return c.Kinds == nil || c.Kinds[kind]
}
