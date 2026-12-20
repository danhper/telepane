// Package e2e runs the real telepane and fakeagent binaries against isolated
// tmux servers: one standing in for the remote host, one for the local
// terminal.
package e2e

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxtest"
)

var telepaneBin, agentBin, claudeBin, codexBin, agyBin string

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "tpe2e")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	telepaneBin = filepath.Join(dir, "telepane")
	agentBin = filepath.Join(dir, "fakeagent")
	// fakeclaude, fakecodex and fakeagy must have the real program names so
	// telepane recognises them by command name.
	if err := os.Mkdir(filepath.Join(dir, "fakeclaude"), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	claudeBin = filepath.Join(dir, "fakeclaude", "claude")
	codexBin = filepath.Join(dir, "fakeclaude", "codex")
	agyBin = filepath.Join(dir, "fakeclaude", "agy")
	for out, pkg := range map[string]string{
		telepaneBin: "../../cmd/telepane",
		agentBin:    "./fakeagent",
		claudeBin:   "./fakeclaude",
		codexBin:    "./fakecodex",
		agyBin:      "./fakeagy",
	} {
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: building %s: %v\n%s", pkg, err, b)
			return 1
		}
	}
	return m.Run()
}

// quote single-quotes s for /bin/sh.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// syncBuffer is a bytes.Buffer safe for a process writing while a test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// freePort returns a loopback port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// pair is a remote tmux server and a local one.
type pair struct {
	t             *testing.T
	remote, local *tmuxtest.Server
}

func newPair(t *testing.T) *pair {
	t.Helper()
	p := &pair{t: t, remote: tmuxtest.Start(t), local: tmuxtest.Start(t)}
	for _, s := range []*tmuxtest.Server{p.remote, p.local} {
		s.Run("set-option", "-s", "extended-keys", "on")
	}
	return p
}

var counter atomic.Int64

func uniq(prefix string) string { return prefix + strconv.FormatInt(counter.Add(1), 10) }

// agentCmd is the shell command that runs fakeagent with flags.
func agentCmd(flags ...string) string {
	parts := []string{quote(agentBin)}
	for _, f := range flags {
		parts = append(parts, quote(f))
	}
	return strings.Join(parts, " ")
}

// startAgent runs fakeagent in a new session of the remote server and
// returns its pane id.
func (p *pair) startAgent(cols, rows int, flags ...string) string {
	p.t.Helper()
	pane := p.remote.NewSession(uniq("agent"), cols, rows, agentCmd(flags...))
	p.remote.WaitForText(pane, "fakeagent")
	return pane
}

// daemon is a running `telepane daemon`.
type daemon struct {
	t      *testing.T
	remote *tmuxtest.Server
	port   int
	cfg    string
	rt     string
	cmd    *exec.Cmd
	log    *syncBuffer
	done   chan struct{}
}

func (d *daemon) addr() string { return "127.0.0.1:" + strconv.Itoa(d.port) }

// baseEnv is the environment every telepane process of a test gets.
func baseEnv(cfg, rt string) []string {
	return []string{"TELEPANE_REQUIRE_SOCKET=1", "TELEPANE_CONFIG=" + cfg, "TELEPANE_RUNTIME_DIR=" + rt}
}

// startDaemon serves the remote server on a free port, waiting until it
// listens. cfgBody is the content of the daemon's config file, if any.
func startDaemon(t *testing.T, remote *tmuxtest.Server, port int, cfgBody string) *daemon {
	t.Helper()
	dir := t.TempDir()
	d := &daemon{t: t, remote: remote, port: port, cfg: filepath.Join(dir, "config.toml"), rt: filepath.Join(dir, "rt")}
	if cfgBody != "" {
		if err := os.WriteFile(d.cfg, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d.start()
	return d
}

// start launches the process; a previous one must be dead. Its port can be
// taken for a moment: other tests' connections get their local ports from the
// same range, and one of them may hold this one. Then start tries again.
func (d *daemon) start() {
	t := d.t
	t.Helper()
	deadline := time.Now().Add(tmuxtest.Timeout)
	for {
		out, ok := d.tryStart()
		if ok {
			return
		}
		if !strings.Contains(out, "address already in use") || time.Now().After(deadline) {
			t.Fatalf("daemon did not start:\n%s", out)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// tryStart launches the process and waits until it listens. When it does not,
// the process is gone and its output returned.
func (d *daemon) tryStart() (out string, ok bool) {
	t := d.t
	t.Helper()
	log := &syncBuffer{}
	cmd := exec.Command(telepaneBin, "daemon",
		"--listen", d.addr(), "--insecure-no-auth",
		"--tmux-socket-path", d.remote.Target.SocketPath)
	cmd.Env = append(os.Environ(), baseEnv(d.cfg, d.rt)...)
	cmd.Stderr = log
	cmd.Stdout = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	deadline := time.Now().Add(tmuxtest.Timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(log.String(), "msg=listening addr=") {
			d.cmd, d.log, d.done = cmd, log, done
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-done
				if t.Failed() {
					t.Logf("daemon log:\n%s", log.String())
				}
			})
			return "", true
		}
		select {
		case <-done:
			return "daemon exited early:\n" + log.String(), false
		case <-time.After(10 * time.Millisecond):
		}
	}
	_ = cmd.Process.Kill()
	<-done
	return "daemon never listened:\n" + log.String(), false
}

// kill stops the daemon with SIGKILL and waits for it to be gone.
func (d *daemon) kill() {
	d.t.Helper()
	_ = d.cmd.Process.Signal(syscall.SIGKILL)
	<-d.done
}

// restart starts a new daemon process on the same port.
func (d *daemon) restart() {
	d.t.Helper()
	d.start()
}

// viewer is a `telepane attach` running in a pane of the local server.
type viewer struct {
	t       *testing.T
	local   *tmuxtest.Server
	session string
	pane    string
}

// startViewer attaches to remotePane through d in a new local session of the
// given size.
func (p *pair) startViewer(d *daemon, remotePane string, cols, rows int, extra ...string) *viewer {
	p.t.Helper()
	return p.startViewerAfter(d, remotePane, cols, rows, "", extra...)
}

// startViewerAfter is startViewer in a pane that first runs the shell command
// before, so that the terminal already shows something when the viewer starts.
func (p *pair) startViewerAfter(d *daemon, remotePane string, cols, rows int, before string, extra ...string) *viewer {
	p.t.Helper()
	env := baseEnv(d.cfg, filepath.Join(filepath.Dir(d.rt), "viewer-rt"))
	args := []string{quote(telepaneBin), "attach", "--addr", d.addr()}
	for _, e := range extra {
		args = append(args, quote(e))
	}
	args = append(args, quote(remotePane))
	var envs []string
	for _, e := range env {
		envs = append(envs, quote(e))
	}
	cmd := "env " + strings.Join(envs, " ") + " " + strings.Join(args, " ") + "; echo VIEWER-EXIT=$?; sleep 600"
	if before != "" {
		cmd = before + "; " + cmd
	}
	v := &viewer{t: p.t, local: p.local, session: uniq("view")}
	v.pane = p.local.NewSession(v.session, cols, rows, cmd)
	return v
}

// directAgent runs fakeagent straight in a new local session.
func (p *pair) directAgent(cols, rows int, flags ...string) string {
	p.t.Helper()
	pane := p.local.NewSession(uniq("direct"), cols, rows, agentCmd(flags...))
	p.local.WaitForText(pane, "fakeagent")
	return pane
}

// typeLocal types literal text into a local pane.
func typeLocal(s *tmuxtest.Server, pane, text string) {
	s.Run("send-keys", "-t", pane, "-l", text)
}

var cursorFmt = "#{cursor_x} #{cursor_y}"

// diffPanes describes how two panes differ, or returns "" when they match
// after normalisation, including their cursor.
func diffPanes(a *tmuxtest.Server, ap string, b *tmuxtest.Server, bp string) string {
	ar, br := tmuxtest.NormalizeRows(a.CaptureRows(ap)), tmuxtest.NormalizeRows(b.CaptureRows(bp))
	var sb strings.Builder
	if len(ar) != len(br) {
		fmt.Fprintf(&sb, "rows: %d vs %d\n", len(ar), len(br))
	}
	for i := range min(len(ar), len(br)) {
		if ar[i] != br[i] {
			fmt.Fprintf(&sb, "row %d:\n remote %q\n local  %q\n", i, ar[i], br[i])
		}
	}
	if ac, bc := a.Display(ap, cursorFmt), b.Display(bp, cursorFmt); ac != bc {
		fmt.Fprintf(&sb, "cursor: remote %s, local %s\n", ac, bc)
	}
	return sb.String()
}

// eventuallyEqual waits until the local pane shows what the remote one does.
func (p *pair) eventuallyEqual(remotePane, localPane string) {
	p.t.Helper()
	var diff string
	ok := pollFor(func() bool {
		diff = diffPanes(p.remote, remotePane, p.local, localPane)
		return diff == ""
	})
	if !ok {
		p.t.Fatalf("local pane %s never matched remote pane %s; last difference:\n%s\nremote:\n%s\nlocal:\n%s",
			localPane, remotePane, diff, p.remote.CaptureText(remotePane), p.local.CaptureText(localPane))
	}
}

func pollFor(cond func() bool) bool {
	deadline := time.Now().Add(tmuxtest.Timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var statusRe = regexp.MustCompile(`bytes=\d+ crc=[0-9a-f]{8} tail=[0-9a-f]*`)

// inputStatus returns the fakeagent's report of the bytes it received.
func inputStatus(s *tmuxtest.Server, pane string) string {
	out, err := s.TryRun("capture-pane", "-p", "-t", pane)
	if err != nil {
		return ""
	}
	return statusRe.FindString(out)
}

// paneSize returns "WxH" of a pane.
func paneSize(s *tmuxtest.Server, pane string) string {
	return s.Display(pane, "#{pane_width}x#{pane_height}")
}

// windowSizeOption returns the window-size option set on the pane's window
// itself, "" when it is unset.
func windowSizeOption(s *tmuxtest.Server, pane string) string {
	out, err := s.TryRun("show-options", "-w", "-t", pane, "window-size")
	if err != nil {
		return "error: " + err.Error()
	}
	return strings.TrimSpace(out)
}

// killPane kills a process started by a local tmux pane, by pid of the pane
// process' child (the viewer).
func (v *viewer) signal(sig syscall.Signal) {
	v.t.Helper()
	pid := v.local.Display(v.pane, "#{pane_pid}")
	out, err := exec.Command("pgrep", "-P", pid).Output()
	if err != nil {
		v.t.Fatalf("no child of pane process %s: %v", pid, err)
	}
	for f := range strings.FieldsSeq(string(out)) {
		n, _ := strconv.Atoi(f)
		_ = syscall.Kill(n, sig)
	}
}
