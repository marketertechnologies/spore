package spore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// attachHost runs spore-attach against a tmux server on a private
// socket holding one session per name. The tmux on PATH passes every
// call through to it except attach and new-session, which only report
// their target and whether tmux resolves it.
type attachHost struct {
	t            *testing.T
	bash, attach string
	home         string
	env          []string
}

func newAttachHost(t *testing.T, sessions ...string) *attachHost {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not available")
	}
	attach, err := filepath.Abs("bootstrap/handover/spore-attach.sh")
	if err != nil {
		t.Fatal(err)
	}
	// A short dir: a test name in the path can pass the socket limit.
	dir, err := os.MkdirTemp("", "att")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	real := tmux + " -f /dev/null -S " + filepath.Join(dir, "s")
	fake := "#!" + bash + `
case "$1" in
attach)
    printf 'ATTACH %s\n' "$3"
    ` + real + ` has-session -t "$3" 2>/dev/null &&
        ` + real + ` display-message -p -t "$3" 'RESOLVED #{session_name}'
    exit 0 ;;
new-session)
    printf 'PILOT %s\n' "$4"
    exit 0 ;;
esac
exec ` + real + ` "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &attachHost{t: t, bash: bash, attach: attach, home: dir, env: []string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + dir,
		"SHELL=" + bash,
		"LANG=C.UTF-8",
	}}
	argv := strings.Fields(real)
	for _, name := range sessions {
		c := exec.Command(argv[0], append(argv[1:], "new-session", "-d", "-s", name, "sleep", "60")...)
		c.Env = h.env
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("new-session %q: %v: %s", name, err, out)
		}
	}
	t.Cleanup(func() {
		c := exec.Command(argv[0], append(argv[1:], "kill-server")...)
		c.Env = h.env
		_ = c.Run()
	})
	return h
}

func (h *attachHost) run(c *exec.Cmd, stdin string) (string, int) {
	h.t.Helper()
	c.Env = h.env
	c.Dir = h.home
	c.Stdin = strings.NewReader(stdin)
	out, err := c.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		h.t.Fatalf("run spore-attach: %v: %s", err, out)
	}
	return strings.ReplaceAll(string(out), "\r", ""), code
}

func (h *attachHost) context() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	h.t.Cleanup(cancel)
	return ctx
}

// piped is a login with no TTY, through a forced command.
func (h *attachHost) piped(cmd string) (string, int) {
	h.t.Helper()
	return h.run(exec.CommandContext(h.context(), h.bash, h.attach, "-c", cmd), "")
}

// tty runs cmd on a pseudo-terminal and types input at it.
func (h *attachHost) tty(args, input string) (string, int) {
	h.t.Helper()
	script, err := exec.LookPath("script")
	if err != nil {
		h.t.Skip("script (util-linux) not available")
	}
	return h.run(exec.CommandContext(h.context(), script, "-qec", h.bash+" "+h.attach+" "+args, "/dev/null"), input)
}

func wantContains(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func wantLacks(t *testing.T, out string, lack ...string) {
	t.Helper()
	for _, w := range lack {
		if strings.Contains(out, w) {
			t.Errorf("output has %q:\n%s", w, out)
		}
	}
}

const (
	coordApp  = "spore/app/coordinator"
	coordApp2 = "spore/app2/coordinator"
)

func TestSporeAttachNoCoordinator(t *testing.T) {
	h := newAttachHost(t, "spore/pilot/default")
	for _, args := range []string{"", "coord", "coord app"} {
		out, code := h.tty(args, "")
		if code != 0 {
			t.Errorf("%q: exit %d", args, code)
		}
		wantContains(t, out, "no coordinator session running", "PILOT spore/pilot/default")
		wantLacks(t, out, "ATTACH")
	}
}

func TestSporeAttachOneCoordinator(t *testing.T) {
	h := newAttachHost(t, coordApp)
	out, code := h.tty("", "")
	if code != 0 {
		t.Errorf("exit %d", code)
	}
	wantContains(t, out, "ATTACH "+coordApp, "RESOLVED "+coordApp)
	wantLacks(t, out, "number to attach")
}

func TestSporeAttachSeveralPick(t *testing.T) {
	h := newAttachHost(t, coordApp, coordApp2)
	for input, want := range map[string]string{
		"1\n":       coordApp,
		"2\n":       coordApp2,
		"9\n2\n":    coordApp2,
		"x\ny\n1\n": coordApp,
	} {
		out, code := h.tty("", input)
		if code != 0 {
			t.Errorf("%q: exit %d", input, code)
		}
		wantContains(t, out, "1) "+coordApp, "2) "+coordApp2, "ATTACH ="+want+":", "RESOLVED "+want)
		wantLacks(t, out, "PILOT")
	}
}

func TestSporeAttachSeveralNoPickOpensPilot(t *testing.T) {
	h := newAttachHost(t, coordApp, coordApp2)
	for _, input := range []string{
		"\n",
		"\x04",
		"9\n0\napp\n",
		"9\n\n",
		"01\n-1\n1 2\n",
		"a[$(touch pwned)]\n$(touch pwned)\n`touch pwned`\n",
	} {
		out, code := h.tty("", input)
		if code != 0 {
			t.Errorf("%q: exit %d", input, code)
		}
		wantContains(t, out, "PILOT spore/pilot/default")
		wantLacks(t, out, "ATTACH")
	}
	if _, err := os.Stat(filepath.Join(h.home, "pwned")); err == nil {
		t.Error("an answer to the prompt ran as code")
	}
}

func TestSporeAttachSeveralNonInteractive(t *testing.T) {
	h := newAttachHost(t, coordApp, coordApp2, "helm/x/coordinator")
	out, code := h.piped("spore-attach")
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	wantContains(t, out,
		"  "+coordApp+"\n    spore-attach coord app\n",
		"  "+coordApp2+"\n    spore-attach coord app2\n",
		"  helm/x/coordinator\n    tmux attach -t =helm/x/coordinator:\n")
	wantLacks(t, out, "ATTACH", "PILOT", "number to attach", "as root")
}

func TestSporeAttachCoordProject(t *testing.T) {
	h := newAttachHost(t, coordApp, coordApp2, "spore/my.app/coordinator")
	for _, project := range []string{"app", "app2", "my.app"} {
		want := "spore/" + project + "/coordinator"
		for _, run := range []func() (string, int){
			func() (string, int) { return h.piped("spore-attach coord " + project) },
			func() (string, int) { return h.tty("coord "+project, "") },
		} {
			out, code := run()
			if code != 0 {
				t.Errorf("%s: exit %d", project, code)
			}
			wantContains(t, out, "ATTACH ="+want+":\n", "RESOLVED "+want+"\n")
		}
	}

	for _, project := range []string{"nope", "ap", "app*", "pilot"} {
		// Unquoted: the script word-splits -c, so quotes would reach it.
		out, code := h.piped("spore-attach coord " + project)
		if code != 1 {
			t.Errorf("%s: exit %d, want 1", project, code)
		}
		wantContains(t, out, "cannot attach to a coordinator for project", "spore-attach coord app2")
		wantLacks(t, out, "ATTACH")
	}
}

// A name that only prefixes a live project is a miss, also when that
// project's session is the single coordinator.
func TestSporeAttachCoordProjectNeverByPrefix(t *testing.T) {
	h := newAttachHost(t, coordApp2)
	out, code := h.piped("spore-attach coord app")
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	wantContains(t, out, "spore-attach coord app2")
	wantLacks(t, out, "ATTACH")

	out, code = h.tty("coord app", "\n")
	if code != 0 {
		t.Errorf("tty: exit %d", code)
	}
	wantContains(t, out, "1) "+coordApp2, "PILOT spore/pilot/default")
	wantLacks(t, out, "ATTACH")
}

func TestSporeAttachSessionNamesAreData(t *testing.T) {
	odd := "spore/$(touch pwned) *;b/coordinator"
	h := newAttachHost(t, odd, coordApp)
	out, _ := h.piped("spore-attach")
	wantContains(t, out, odd)
	out, code := h.tty("", "1\n")
	if code != 0 {
		t.Errorf("exit %d", code)
	}
	wantContains(t, out, "ATTACH ="+odd+":\n", "RESOLVED "+odd+"\n")
	if _, err := os.Stat(filepath.Join(h.home, "pwned")); err == nil {
		t.Error("a session name ran as code")
	}
}
