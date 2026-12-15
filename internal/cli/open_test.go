package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/server"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// fixture is a remote tmux server with an in-process daemon, and a local tmux
// server standing in for the one the commands under test run inside.
type fixture struct {
	remote, local *tmuxtest.Server
	addr          string
	runtimeDir    string
	configFile    string
	stub          string
}

// newFixture sets the environment of a command run from a pane of the local
// server. Tests using it must not run in parallel.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{remote: tmuxtest.Start(t), local: tmuxtest.Start(t)}

	cfg := config.Default()
	cfg.Peers.Discover = false
	srv, err := server.New(server.Options{
		Config: cfg, Target: f.remote.Target, NoAuth: true, ListenAddr: "127.0.0.1:0",
		RuntimeDir: t.TempDir(), Version: "v-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	})
	select {
	case <-srv.Ready():
	case err := <-done:
		t.Fatalf("daemon stopped: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon not ready")
	}
	f.addr = srv.Addr().String()

	dir := t.TempDir()
	f.runtimeDir = filepath.Join(dir, "runtime")
	f.configFile = filepath.Join(dir, "config.toml")
	if err := os.WriteFile(f.configFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The stand-in for the viewer: it shows how it was started.
	f.stub = filepath.Join(dir, "stub-viewer")
	script := "#!/bin/sh\nprintf 'STUB'\nfor a; do printf ' [%s]' \"$a\"; done\n" +
		"echo\necho \"RD=${TELEPANE_RUNTIME_DIR##*/} CFG=${TELEPANE_CONFIG##*/}\"\nsleep 600\n"
	if err := os.WriteFile(f.stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	old := viewerExecutable
	viewerExecutable = f.stub
	t.Cleanup(func() { viewerExecutable = old })

	t.Setenv(config.EnvRuntimeDir, f.runtimeDir)
	t.Setenv(config.EnvConfig, f.configFile)
	t.Setenv("TMUX", f.local.Target.SocketPath+",1,0")
	t.Setenv("TMUX_PANE", f.local.Display("main:", "#{pane_id}"))
	return f
}

// cacheHost records a host and some of its panes in the fleet cache the
// commands read.
func (f *fixture) cacheHost(t *testing.T, host string, panes ...fleet.PaneJSON) {
	t.Helper()
	c := &fleet.Cache{Dir: f.runtimeDir}
	if err := c.WriteHost(&fleet.HostFile{Host: host, Addr: f.addr, Connected: true, Panes: panes}); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRoot()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return strings.TrimSpace(out.String()), err
}

func mustRun(t *testing.T, args ...string) string {
	t.Helper()
	out, err := run(t, args...)
	if err != nil {
		t.Fatalf("telepane %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// shown maps the local windows that carry the target option to their target.
func (f *fixture) shown() map[string]string {
	out := map[string]string{}
	for line := range strings.SplitSeq(f.local.Run("list-windows", "-a", "-F", "#{window_id} #{@telepane_target}"), "\n") {
		id, v, _ := strings.Cut(line, " ")
		if v != "" {
			out[id] = v
		}
	}
	return out
}

func (f *fixture) windowCount() int {
	return len(strings.Split(f.local.Run("list-windows", "-a", "-F", "#{window_id}"), "\n"))
}

func TestOpenCreatesWindowRunningTheViewer(t *testing.T) {
	f := newFixture(t)
	f.cacheHost(t, "remotebox", fleet.PaneJSON{ID: "%7", Title: "build log", Command: "zsh"})
	before := f.windowCount()

	win := mustRun(t, "open", "--print", "remotebox:7")
	if !strings.HasPrefix(win, "@") {
		t.Fatalf("--print printed %q, want a window id", win)
	}
	if got := f.windowCount(); got != before+1 {
		t.Fatalf("windows = %d, want %d", got, before+1)
	}
	if got := f.shown(); len(got) != 1 || got[win] != "remotebox:%7" {
		t.Fatalf("windows with the option = %v, want %s: remotebox:%%7", got, win)
	}
	if got := f.local.Display(win, "#{window_name}"); got != "build log@remotebox" {
		t.Errorf("window name = %q", got)
	}
	pane := f.local.Display(win, "#{pane_id}")
	f.local.WaitForText(pane, "STUB [attach] [--] [remotebox:%7]")
	f.local.WaitForText(pane, "RD=runtime CFG=config.toml")
	if got := f.local.Display(win, "#{remain-on-exit}"); got != "off" {
		t.Errorf("remain-on-exit = %q", got)
	}
}

func TestOpenWindowNames(t *testing.T) {
	f := newFixture(t)
	f.cacheHost(t, "remotebox",
		fleet.PaneJSON{ID: "%1", Command: "vim"},
		fleet.PaneJSON{ID: "%2", Title: strings.Repeat("x", 40)})
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"remotebox:%1"}, "vim@remotebox"},
		{[]string{"remotebox:%2"}, strings.Repeat("x", 23) + "…@remotebox"},
		{[]string{"remotebox:%3"}, "%3@remotebox"},
		{[]string{"--name", "mine", "remotebox:%4"}, "mine@remotebox"},
		{[]string{"--addr", "127.0.0.1:1", "%5"}, "%5@127.0.0.1:1"},
	} {
		win := mustRun(t, append([]string{"open", "--print"}, tt.args...)...)
		if got := f.local.Display(win, "#{window_name}"); got != tt.want {
			t.Errorf("open %v: name %q, want %q", tt.args, got, tt.want)
		}
	}
}

func TestOpenPassesAddrAndConfigToTheViewer(t *testing.T) {
	f := newFixture(t)
	win := mustRun(t, "open", "--print", "--addr", "10.0.0.1:99", "remotebox:%2")
	f.local.WaitForText(f.local.Display(win, "#{pane_id}"), "STUB [attach] [--addr] [10.0.0.1:99] [--] [remotebox:%2]")
}

func TestOpenTwiceFocusesTheSameWindow(t *testing.T) {
	f := newFixture(t)
	first := mustRun(t, "open", "--print", "remotebox:%7")
	n := f.windowCount()
	if again := mustRun(t, "open", "--print", "REMOTEBOX:7"); again != first {
		t.Fatalf("second open printed %s, want %s", again, first)
	}
	if got := f.windowCount(); got != n {
		t.Fatalf("windows = %d, want %d", got, n)
	}
	other := mustRun(t, "open", "--print", "remotebox:%8")
	if other == first || f.windowCount() != n+1 {
		t.Fatalf("a different target must get its own window (got %s, %d windows)", other, f.windowCount())
	}
	if got := f.shown(); len(got) != 2 {
		t.Fatalf("windows with the option = %v", got)
	}
}

func clientWindow(f *fixture) string {
	return f.local.Run("list-clients", "-F", "#{client_session} #{window_id}")
}

func TestOpenFocusesInvokingClient(t *testing.T) {
	f := newFixture(t)
	f.local.AttachClient("main", 80, 24)
	f.local.Eventually("client on main", func() bool { return strings.HasPrefix(clientWindow(f), "main ") })

	win := mustRun(t, "open", "remotebox:%7")
	if win != "" {
		t.Errorf("open printed %q without --print", win)
	}
	id := ""
	for k := range f.shown() {
		id = k
	}
	f.local.Eventually("client to show the new window", func() bool { return clientWindow(f) == "main "+id })

	// Opening the first window again after moving away focuses it again.
	f.local.Run("select-window", "-t", "main:0")
	f.local.Eventually("client back on window 0", func() bool { return clientWindow(f) != "main "+id })
	mustRun(t, "open", "remotebox:%7")
	f.local.Eventually("client to return", func() bool { return clientWindow(f) == "main "+id })
}

func TestOpenPrintDoesNotChangeFocus(t *testing.T) {
	f := newFixture(t)
	f.local.AttachClient("main", 80, 24)
	f.local.Eventually("client on main", func() bool { return strings.HasPrefix(clientWindow(f), "main ") })
	was := clientWindow(f)
	win := mustRun(t, "open", "--print", "remotebox:%7")
	win2 := mustRun(t, "open", "--print", "remotebox:%7")
	if win != win2 {
		t.Fatal("not the same window")
	}
	if got := clientWindow(f); got != was {
		t.Errorf("client moved from %q to %q", was, got)
	}
	if got := f.local.Display("main:", "#{window_id}"); got != strings.Fields(was)[1] {
		t.Errorf("current window changed to %s", got)
	}
}

func TestOpenSwitchesTheInvokingClientToAnotherSession(t *testing.T) {
	f := newFixture(t)
	f.local.NewSession("other", 80, 24, "sleep 600")
	f.local.NewSession("bystander", 80, 24, "sleep 600")
	f.local.AttachClient("main", 80, 24)
	f.local.AttachClient("bystander", 80, 24)
	clients := func() string {
		return f.local.Run("list-clients", "-F", "#{client_session}")
	}
	f.local.Eventually("both clients attached", func() bool {
		return strings.Contains(clients(), "main") && strings.Contains(clients(), "bystander")
	})

	// A window in the other session already shows the target.
	win := f.local.Run("new-window", "-d", "-P", "-F", "#{window_id}", "-t", "other:", "sleep 600")
	f.local.Run("set-option", "-w", "-t", win, targetOption, "remotebox:%7")
	n := f.windowCount()

	mustRun(t, "open", "remotebox:%7")
	f.local.Eventually("invoking client to change session", func() bool {
		return !strings.Contains(clients(), "main") && strings.Contains(clients(), "other")
	})
	if !strings.Contains(clients(), "bystander") {
		t.Errorf("the bystander client was switched: %s", clients())
	}
	if got := f.local.Display("other:", "#{window_id}"); got != win {
		t.Errorf("window %s is not current in its session (%s)", win, got)
	}
	if f.windowCount() != n {
		t.Error("a window was created")
	}
}

func TestOpenCreatesInTheInvokingSession(t *testing.T) {
	f := newFixture(t)
	other := f.local.NewSession("other", 80, 24, "sleep 600")
	t.Setenv("TMUX_PANE", other)
	win := mustRun(t, "open", "--print", "remotebox:%7")
	if got := f.local.Display(win, "#{session_name}"); got != "other" {
		t.Errorf("window created in session %q", got)
	}
}

func TestOpenOutsideTmuxAttaches(t *testing.T) {
	newFixture(t)
	t.Setenv("TMUX", "")
	in, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	cmd := NewRoot()
	cmd.SetIn(in)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"open", "remotebox:%7"})
	err = cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "not a terminal") {
		t.Fatalf("err = %v, want the attach refusal", err)
	}
}

func TestOpenRejectsBadTarget(t *testing.T) {
	f := newFixture(t)
	n := f.windowCount()
	if _, err := run(t, "open", "nonsense"); err == nil {
		t.Fatal("expected an error")
	}
	if f.windowCount() != n {
		t.Error("a window was created")
	}
}

func TestLocalTmuxFromEnv(t *testing.T) {
	t.Setenv("TMUX", "")
	if _, ok, err := localTmuxFromEnv(); ok || err != nil {
		t.Fatalf("outside tmux: ok=%v err=%v", ok, err)
	}
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1234,3")
	l, ok, err := localTmuxFromEnv()
	if !ok || err != nil || l.target.SocketPath != "/tmp/tmux-1000/default" || l.session != "$3" {
		t.Fatalf("got %+v ok=%v err=%v", l, ok, err)
	}
	t.Setenv("TMUX", ",1,2")
	if _, _, err := localTmuxFromEnv(); err == nil {
		t.Fatal("expected an error for a missing socket")
	}
}
