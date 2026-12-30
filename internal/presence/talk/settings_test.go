package talk

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func writeSettings(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spore", "presence", "talk.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func fakeMounts(t *testing.T, content string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountInfo
	mountInfo = p
	t.Cleanup(func() { mountInfo = old })
}

func TestSettingsDisabled(t *testing.T) {
	fakeMounts(t, "")
	if _, err := LoadSettings(filepath.Join(t.TempDir(), "spore", "presence", "talk.toml")); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("no file: %v, want ErrNotConfigured", err)
	}
	for _, content := range []string{"", "enabled = false\n", "# enabled = true\ntoken = \"x\"\n"} {
		s, err := LoadSettings(writeSettings(t, content, 0o600))
		if err != nil || s.Enabled {
			t.Errorf("%q: enabled=%v err=%v, want disabled", content, s.Enabled, err)
		}
	}
}

func TestSettingsLooseMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o644} {
		for _, enabled := range []string{"true", "false"} {
			path := writeSettings(t, "enabled = "+enabled+"\ntoken = \""+testToken+"\"\n", mode)
			_, err := LoadSettings(path)
			if err == nil || !strings.Contains(err.Error(), "chmod 600") {
				t.Errorf("mode %o enabled %s: %v, want refusal", mode, enabled, err)
			}
			if err != nil && strings.Contains(err.Error(), testToken) {
				t.Errorf("error repeats the token: %v", err)
			}
		}
	}
}

func TestSettingsNonLoopbackRefused(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:8377", ":8377", "[::]:8377", "192.168.1.5:8377", "example.test:8377", "127.0.0.1", "127.0.0.1:http", ""} {
		path := writeSettings(t, "enabled = true\ntoken = \""+testToken+"\"\nlisten = \""+addr+"\"\n", 0o600)
		if _, err := LoadSettings(path); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("listen %q: %v, want refusal", addr, err)
		}
		if ln, err := Listen(addr); err == nil {
			ln.Close()
			t.Errorf("Listen(%q) succeeded", addr)
		}
	}
	for addr, want := range map[string]string{"127.0.0.1:0": "127.0.0.1", "localhost:0": "127.0.0.1", "127.3.2.1:0": "127.3.2.1"} {
		ln, err := Listen(addr)
		if err != nil {
			t.Errorf("Listen(%q): %v", addr, err)
			continue
		}
		if !strings.HasPrefix(ln.Addr().String(), want+":") {
			t.Errorf("Listen(%q) bound %s", addr, ln.Addr())
		}
		ln.Close()
	}
}

func TestListenInUseOmitsAddress(t *testing.T) {
	first, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	_, err = Listen(first.Addr().String())
	if err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("second bind: %v", err)
	}
}

func TestSettingsErrorsNeverRepeatValues(t *testing.T) {
	const secret = "s3cr3t-value-s3cr3t-value-s3cr3t-value"
	for _, content := range []string{
		"enabled = true\ntoken " + secret,
		"enabled = " + secret,
		"enabled = true\n" + secret + " = 1",
		"enabled = true\ntoken = \"" + testToken + "\"\nhosts = [" + secret + "]",
		"enabled = true\ntoken = \"" + testToken + "\"\nhosts = [\"https://" + secret + "\"]",
		"enabled = true\ntoken = \"" + testToken + "\"\nlisten = \"" + secret + ":1\"",
		"[" + secret + "]\nenabled = true",
		"enabled = true\ntoken = \"short\"",
	} {
		_, err := LoadSettings(writeSettings(t, content, 0o600))
		if err == nil {
			t.Errorf("%q: accepted", content)
		} else if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "short\"") {
			t.Errorf("error repeats a value: %v", err)
		}
	}
}

func TestSettingsInit(t *testing.T) {
	fakeMounts(t, "")
	path := filepath.Join(t.TempDir(), "spore", "presence", "talk.toml")
	if err := InitSettings(path); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Enabled || len(s.Token) != 64 || s.Listen != DefaultListen {
		t.Errorf("enabled=%v token length %d listen %q", s.Enabled, len(s.Token), s.Listen)
	}
	for p, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode %o, want %o", p, got, want)
		}
	}
	if err := InitSettings(path); err == nil {
		t.Error("second --init overwrote the file")
	}
	again, err := LoadSettings(path)
	if err != nil || again.Token != s.Token {
		t.Errorf("token changed: %v", err)
	}
}

func TestSettingsMasked(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "spore", "presence", "talk.toml")
	spore := filepath.Join(base, "spore")

	for name, mounts := range map[string]string{
		"tmpfs over spore's config dir": "40 30 0:50 / " + spore + " ro,nosuid - tmpfs tmpfs rw\n",
		"/dev/null over the file":       "41 30 0:6 /null " + path + " ro,nosuid,nodev - devtmpfs devtmpfs rw\n",
	} {
		fakeMounts(t, mounts)
		if _, err := LoadSettings(path); !errors.Is(err, ErrMasked) {
			t.Errorf("%s: %v, want ErrMasked", name, err)
		}
		if err := InitSettings(path); !errors.Is(err, ErrMasked) {
			t.Errorf("%s: --init %v, want ErrMasked", name, err)
		}
	}
	for name, mounts := range map[string]string{
		"tmpfs above the config dir": "40 30 0:50 / " + base + " rw - tmpfs tmpfs rw\n",
		"a bind of real storage":     "42 30 8:1 /persist/spore " + spore + " rw - ext4 /dev/sda1 rw\n",
	} {
		fakeMounts(t, mounts)
		if _, err := LoadSettings(path); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s: %v, want ErrNotConfigured", name, err)
		}
	}

	// A device where the file should be is a mask, not a loose mode.
	fakeMounts(t, "")
	if _, err := LoadSettings(os.DevNull); !errors.Is(err, ErrMasked) {
		t.Errorf("/dev/null: %v, want ErrMasked", err)
	}
}
