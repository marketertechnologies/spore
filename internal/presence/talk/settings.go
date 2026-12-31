// Package talk is the push-to-talk page of `spore presence`: its host
// settings, the message store, and the loopback HTTP server. See
// docs/presence-talk.md.
package talk

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/versality/spore/internal/sporetoml"
)

// DefaultListen is used when the settings name no listen address.
const DefaultListen = "127.0.0.1:8377"

const (
	minTokenLen     = 32
	maxSettingsSize = 16 << 10
)

var (
	// ErrNotConfigured means there is no settings file: talk is off.
	ErrNotConfigured = errors.New("talk: no settings file")
	// ErrMasked means this process cannot see the settings, so it
	// cannot tell whether talk is on.
	ErrMasked = errors.New("talk: settings are hidden from this process (a sandbox masks them, or this user may not read them); this does not mean talk is off: run the command from a host shell")
)

// Settings is talk.toml. Its values are private: no error from this
// package repeats one.
type Settings struct {
	Enabled bool
	Token   string
	Listen  string
	Hosts   []string
}

// SettingsPath is <XDG_CONFIG_HOME or ~/.config>/spore/presence/talk.toml.
func SettingsPath() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("talk: %w", err)
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "spore", "presence", "talk.toml"), nil
}

// LoadSettings reads the settings file at path. A group- or
// world-accessible file is refused, enabled or not.
func LoadSettings(path string) (Settings, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if masked(path) {
			return Settings{}, ErrMasked
		}
		return Settings{}, ErrNotConfigured
	case errors.Is(err, fs.ErrPermission):
		return Settings{}, ErrMasked
	case err != nil:
		return Settings{}, fmt.Errorf("talk: open settings: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Settings{}, fmt.Errorf("talk: stat settings: %w", err)
	}
	// A sandbox hides a single file behind /dev/null, whose 0666 mode
	// must not be reported as the operator's file being loose.
	if !fi.Mode().IsRegular() {
		return Settings{}, ErrMasked
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return Settings{}, fmt.Errorf("talk: %s has mode %04o; it holds the login token: chmod 600 it", path, perm)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSettingsSize+1))
	if err != nil {
		return Settings{}, fmt.Errorf("talk: read settings: %w", err)
	}
	if len(b) > maxSettingsSize {
		return Settings{}, fmt.Errorf("talk: %s is larger than %d bytes", path, maxSettingsSize)
	}
	s, err := parseSettings(string(b))
	if err != nil {
		return Settings{}, fmt.Errorf("talk: %s: %w", path, err)
	}
	return s, nil
}

// parseSettings drops the sporetoml error text on purpose: it quotes
// the offending line, which may hold the token.
func parseSettings(content string) (Settings, error) {
	for i, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			return Settings{}, fmt.Errorf("line %d: the file takes no [sections]", i+1)
		}
	}
	entries, err := sporetoml.ParseSection(content, "")
	if err != nil {
		return Settings{}, errors.New("a line is not `key = value`")
	}
	s := Settings{Listen: DefaultListen}
	for _, e := range entries {
		bad := func(want string) (Settings, error) {
			return Settings{}, fmt.Errorf("line %d: want %s", e.Line, want)
		}
		switch e.Key {
		case "enabled":
			v, err := e.Bool()
			if err != nil {
				return bad("enabled = true or false")
			}
			s.Enabled = v
		case "token":
			s.Token = e.Value
		case "listen":
			s.Listen = e.Value
		case "hosts":
			list, err := e.Strings()
			if err != nil {
				return bad("hosts as a one-line array of strings")
			}
			s.Hosts = nil
			for _, h := range list {
				name, ok := hostName(h)
				if !ok {
					return bad("plain host names in hosts, without scheme, port or wildcard")
				}
				s.Hosts = append(s.Hosts, name)
			}
		default:
			return bad("one of the keys enabled, token, listen, hosts")
		}
	}
	if !s.Enabled {
		return s, nil
	}
	if len(s.Token) < minTokenLen {
		return Settings{}, fmt.Errorf("token is missing or shorter than %d characters; delete the file and run `spore presence serve --init`", minTokenLen)
	}
	if s.Listen, err = loopbackAddr(s.Listen); err != nil {
		return Settings{}, err
	}
	return s, nil
}

func hostName(h string) (string, bool) {
	h = strings.ToLower(strings.TrimSuffix(strings.Trim(strings.TrimSpace(h), "[]"), "."))
	if h == "" || strings.ContainsAny(h, "/* \t@?#") {
		return "", false
	}
	if strings.Contains(h, ":") && net.ParseIP(h) == nil {
		return "", false
	}
	return h, true
}

// loopbackAddr accepts a loopback IP literal or "localhost" (bound as
// 127.0.0.1, whatever the host resolves it to) with a numeric port.
func loopbackAddr(addr string) (string, error) {
	refuse := errors.New("listen must be a loopback address with a port, such as " + DefaultListen)
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", refuse
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return "", refuse
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return "", refuse
	}
	return net.JoinHostPort(host, port), nil
}

// InitSettings writes an enabled settings file with a new 256-bit
// token. It never overwrites one.
func InitSettings(path string) error {
	if masked(path) {
		return ErrMasked
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("talk: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("talk: %w", err)
	}
	token, err := randomHex(32)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("talk: %s exists; delete it first to get a new token", path)
	}
	if err != nil {
		return fmt.Errorf("talk: %w", err)
	}
	_, err = fmt.Fprintf(f, `# spore presence talk. Private: the token is the page's login.
enabled = true
token = %q
# listen = %q
# hosts = ["name-a-proxy-serves-this-under"]
`, token, DefaultListen)
	if err = errors.Join(err, f.Chmod(0o600), f.Close()); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("talk: %w", err)
	}
	return nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("talk: random: %w", err)
	}
	return hex.EncodeToString(b), nil
}
