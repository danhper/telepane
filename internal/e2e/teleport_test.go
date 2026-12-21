package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// These tests run `telepane teleport` between two daemons, each serving its
// own tmux server and each with its own home directory, as two machines would.

const sessionUUID = "11111111-2222-4333-8444-555555555555"

// machine is a daemon, the tmux server it serves, and the home it works in.
type machine struct {
	t    *testing.T
	srv  *tmuxtest.Server
	home string
	d    *daemon
}

// cleanEnv is the environment of this process without what would point a
// child at the developer's tmux server or Claude Code configuration.
func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "TMUX", "TMUX_PANE", "CLAUDE_CONFIG_DIR", "CODEX_HOME":
			continue
		}
		env = append(env, kv)
	}
	return env
}

func newMachine(t *testing.T) *machine { return newMachineWith(t, false) }

// newMachineWith is newMachine; noClaude makes `claude` a command that fails
// in the machine's panes, as on a machine where the agent is not installed.
// (A function of the shell, not a PATH without it: a real Claude Code may be
// installed where the tests run, and must never be started by them.)
func newMachineWith(t *testing.T, noClaude bool) *machine {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "tph")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	if home, err = filepath.EvalSymlinks(home); err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, srv: tmuxtest.Start(t), home: home}
	// Login shells read /etc/profile, which resets PATH: put fakeclaude back
	// where the shells of the panes look for it, so that a real Claude Code
	// is never started by mistake. Shells also do not leave a history file in
	// the home when it is removed.
	profile := "PATH=" + quote(filepath.Dir(claudeBin)) + ":$PATH\nexport PATH\nunset HISTFILE\n"
	if noClaude {
		profile += "claude() { echo 'claude: command not found'; return 127; }\n"
	}
	writeFile(t, filepath.Join(home, ".profile"), profile)
	// The global environment only reaches panes created afterwards. It does
	// not carry PATH: tmux gives a pane the PATH of the client that created
	// it, which for the daemon's panes is the daemon's own (see below).
	m.srv.Run("set-environment", "-g", "HOME", home)
	m.srv.Run("set-environment", "-g", "-r", "CLAUDE_CONFIG_DIR")
	m.srv.Run("set-environment", "-g", "-r", "CODEX_HOME")
	m.d = startHomeDaemon(t, m.srv, home)
	return m
}

// startHomeDaemon is startDaemon for a daemon whose HOME is home.
func startHomeDaemon(t *testing.T, srv *tmuxtest.Server, home string) *daemon {
	t.Helper()
	dir := t.TempDir()
	d := &daemon{t: t, remote: srv, cfg: filepath.Join(dir, "config.toml"), rt: filepath.Join(dir, "rt")}
	deadline := time.Now().Add(tmuxtest.Timeout)
	for {
		d.port = freePort(t)
		log := &syncBuffer{}
		cmd := exec.Command(telepaneBin, "daemon",
			"--listen", d.addr(), "--insecure-no-auth", "--tmux-socket-path", srv.Target.SocketPath)
		cmd.Env = append(append(cleanEnv(), baseEnv(d.cfg, d.rt)...), "HOME="+home,
			"PATH="+filepath.Dir(claudeBin)+":"+os.Getenv("PATH"))
		cmd.Stderr, cmd.Stdout = log, log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		listening := false
		for wait := time.Now().Add(tmuxtest.Timeout); !listening && time.Now().Before(wait); {
			if strings.Contains(log.String(), "msg=listening addr=") {
				listening = true
				break
			}
			select {
			case <-done:
				wait = time.Time{} // it exited: stop waiting
			case <-time.After(10 * time.Millisecond):
			}
		}
		if listening {
			d.cmd, d.log, d.done = cmd, log, done
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-done
				if t.Failed() {
					t.Logf("daemon log (%s):\n%s", home, log.String())
				}
			})
			return d
		}
		_ = cmd.Process.Kill()
		<-done
		if !strings.Contains(log.String(), "address already in use") || time.Now().After(deadline) {
			t.Fatalf("daemon did not start:\n%s", log.String())
		}
	}
}

func (m *machine) shellPane(dir string) string {
	m.t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.t.Fatal(err)
	}
	return m.srv.Run("new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "main:", "-c", dir)
}

func (m *machine) typeLine(pane, line string) {
	m.t.Helper()
	m.srv.Run("send-keys", "-t", pane, "-l", "--", line)
	m.srv.Run("send-keys", "-t", pane, "Enter")
}

// history is everything a pane shows, scrollback included, with wrapped rows
// joined.
func (m *machine) history(pane string) string {
	out, err := m.srv.TryRun("capture-pane", "-p", "-J", "-S", "-", "-t", pane)
	if err != nil {
		return ""
	}
	return out
}

func (m *machine) waitText(pane, sub string) {
	m.t.Helper()
	var last string
	ok := pollFor(func() bool { last = m.history(pane); return strings.Contains(last, sub) })
	if !ok {
		m.t.Fatalf("pane %s never showed %q; it shows:\n%s", pane, sub, last)
	}
}

func (m *machine) panes() []string {
	out, err := m.srv.TryRun("list-panes", "-a", "-F", "#{pane_id}")
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}

func (m *machine) hasPane(pane string) bool {
	for _, p := range m.panes() {
		if p == pane {
			return true
		}
	}
	return false
}

// answers checks that the shell in pane runs a command and shows its output.
func (m *machine) answers(pane, tag string) {
	m.t.Helper()
	m.typeLine(pane, "echo ECHO-"+tag+"-$((20+22))")
	m.waitText(pane, "ECHO-"+tag+"-42")
}

// stagingEmpty waits until the daemon keeps no files of a teleport.
func (m *machine) stagingEmpty() {
	m.t.Helper()
	dir := filepath.Join(m.d.rt, "teleport")
	var left []string
	ok := pollFor(func() bool {
		left = nil
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			left = append(left, e.Name())
		}
		return len(left) == 0
	})
	if !ok {
		m.t.Fatalf("%s still holds %v", dir, left)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cleanEnv(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimRight(string(out), "\n")
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type gitState struct{ head, branch, porcelain string }

func repoState(t *testing.T, dir string) gitState {
	t.Helper()
	return gitState{
		head:      gitOut(t, dir, "rev-parse", "HEAD"),
		branch:    gitOut(t, dir, "branch", "--show-current"),
		porcelain: gitOut(t, dir, "status", "--porcelain"),
	}
}

// world is a source machine, a target machine, and the client between them.
type world struct {
	t        *testing.T
	src, dst *machine
	cfg, rt  string

	srcRepo, dstRepo string
	srcBefore        gitState
	dstBefore        gitState
	dstPanesBefore   int
}

func newWorld(t *testing.T) *world { return newWorldWith(t, false) }

// newWorldWith is newWorld; dstNoClaude is as noClaude of newMachineWith for
// the target.
func newWorldWith(t *testing.T, dstNoClaude bool) *world {
	t.Helper()
	dir := t.TempDir()
	w := &world{t: t, src: newMachine(t), dst: newMachineWith(t, dstNoClaude), cfg: filepath.Join(dir, "client.toml"), rt: filepath.Join(dir, "client-rt")}
	w.dstPanesBefore = len(w.dst.panes())
	return w
}

// setupGit makes a repository on the source and a clone of it on the target
// at dstRel under the target's home, then leaves the source ahead of the clone
// and with uncommitted changes.
func (w *world) setupGit(dstRel string) {
	t := w.t
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	w.srcRepo = filepath.Join(w.src.home, "proj")
	w.dstRepo = filepath.Join(w.dst.home, dstRel)
	if err := os.MkdirAll(w.srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, w.srcRepo, "init", "-q", "-b", "main")
	config := func(dir string) {
		gitOut(t, dir, "config", "user.name", "Tele Port")
		gitOut(t, dir, "config", "user.email", "tele@example.com")
		gitOut(t, dir, "config", "commit.gpgsign", "false")
	}
	config(w.srcRepo)
	writeFile(t, filepath.Join(w.srcRepo, ".gitignore"), "ignored.txt\n")
	writeFile(t, filepath.Join(w.srcRepo, "README.md"), "readme\n")
	writeFile(t, filepath.Join(w.srcRepo, "a.txt"), "a\n")
	writeFile(t, filepath.Join(w.srcRepo, "del.txt"), "to delete\n")
	writeFile(t, filepath.Join(w.srcRepo, "sub", "s.txt"), "s\n")
	gitOut(t, w.srcRepo, "add", "-A")
	gitOut(t, w.srcRepo, "commit", "-q", "-m", "initial")
	if err := os.MkdirAll(filepath.Dir(w.dstRepo), 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, w.srcRepo, "clone", "-q", w.srcRepo, w.dstRepo)
	config(w.dstRepo)

	writeFile(t, filepath.Join(w.srcRepo, "newer.txt"), "committed after the clone\n")
	gitOut(t, w.srcRepo, "add", "-A")
	gitOut(t, w.srcRepo, "commit", "-q", "-m", "second")
	writeFile(t, filepath.Join(w.srcRepo, "a.txt"), "a, changed\n")
	if err := os.Remove(filepath.Join(w.srcRepo, "del.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.srcRepo, "fresh", "dir", "n.txt"), "new file\n")
	writeFile(t, filepath.Join(w.srcRepo, "ignored.txt"), "ignored\n")
	w.srcBefore, w.dstBefore = repoState(t, w.srcRepo), repoState(t, w.dstRepo)
	if w.srcBefore.porcelain == "" {
		t.Fatal("the source has no changes")
	}
}

// markerPane starts a shell in dir that has printed enough to have scrollback.
func (m *machine) markerPane(dir string) string {
	m.t.Helper()
	pane := m.shellPane(dir)
	m.typeLine(pane, `i=1; while [ $i -le 150 ]; do printf 'MARK-%03d\n' $i; i=$((i+1)); done; echo READY-$((1+1))`)
	m.waitText(pane, "READY-2")
	return pane
}

type result struct {
	stdout, stderr string
	code           int
}

func (r result) String() string {
	return "exit " + strings.TrimSpace(string(rune('0'+r.code%10))) + "\nstdout:\n" + r.stdout + "\nstderr:\n" + r.stderr
}

func (w *world) clientEnv() []string {
	return append(cleanEnv(), baseEnv(w.cfg, w.rt)...)
}

// teleport runs the command line client with args after the two addresses.
func (w *world) teleport(args ...string) result {
	t := w.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	full := append([]string{"teleport", "--addr", w.src.d.addr(), "--to-addr", w.dst.d.addr()}, args...)
	cmd := exec.CommandContext(ctx, telepaneBin, full...)
	cmd.Env = w.clientEnv()
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	r := result{stdout: strings.TrimSpace(so.String()), stderr: se.String()}
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("telepane teleport: %v", err)
		}
		r.code = ee.ExitCode()
	}
	return r
}

var paneRe = regexp.MustCompile(`^%\d+$`)

// ok fails the test unless the command succeeded, and returns the new pane.
func (w *world) ok(r result) string {
	w.t.Helper()
	if r.code != 0 || !paneRe.MatchString(r.stdout) {
		w.t.Fatalf("teleport failed (exit %d)\nstdout: %q\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if !w.dst.hasPane(r.stdout) {
		w.t.Fatalf("pane %s is not on the target: %v", r.stdout, w.dst.panes())
	}
	return r.stdout
}

// refused checks that the command failed with a message that has want.
func (w *world) refused(r result, want ...string) {
	w.t.Helper()
	if r.code == 0 {
		w.t.Fatalf("teleport succeeded, stdout %q, stderr:\n%s", r.stdout, r.stderr)
	}
	for _, s := range want {
		if !strings.Contains(r.stderr, s) {
			w.t.Fatalf("stderr does not mention %q:\n%s", s, r.stderr)
		}
	}
	if strings.TrimSpace(r.stderr) == "" {
		w.t.Fatal("the failure has no message")
	}
}

func (w *world) noRefs() {
	w.t.Helper()
	for _, repo := range []string{w.srcRepo, w.dstRepo} {
		if repo == "" {
			continue
		}
		if refs := gitOut(w.t, repo, "for-each-ref", "refs/telepane"); refs != "" {
			w.t.Fatalf("%s keeps refs:\n%s", repo, refs)
		}
	}
}

// untouched checks that a refused teleport changed nothing.
func (w *world) untouched() {
	t := w.t
	t.Helper()
	if w.srcRepo != "" {
		if got := repoState(t, w.srcRepo); got != w.srcBefore {
			t.Fatalf("the source repository changed:\nbefore %+v\nafter  %+v", w.srcBefore, got)
		}
		if got := repoState(t, w.dstRepo); got != w.dstBefore {
			t.Fatalf("the target repository changed:\nbefore %+v\nafter  %+v", w.dstBefore, got)
		}
	}
	w.noRefs()
	w.src.stagingEmpty()
	w.dst.stagingEmpty()
	if n := len(w.dst.panes()); n != w.dstPanesBefore {
		t.Fatalf("the target has %d panes, had %d: %v", n, w.dstPanesBefore, w.dst.panes())
	}
}

// moved checks that the work tree of the source is now that of the target.
func (w *world) moved() {
	t := w.t
	t.Helper()
	s, d := repoState(t, w.srcRepo), repoState(t, w.dstRepo)
	if s != w.srcBefore {
		t.Errorf("the source repository changed:\nbefore %+v\nafter  %+v", w.srcBefore, s)
	}
	if d.head != s.head || d.branch != s.branch {
		t.Errorf("target is at %s on %q, source at %s on %q", d.head, d.branch, s.head, s.branch)
	}
	if d.porcelain != s.porcelain {
		t.Errorf("target status:\n%s\nsource status:\n%s", d.porcelain, s.porcelain)
	}
	for _, f := range []string{"a.txt", "fresh/dir/n.txt", "newer.txt", "README.md", "sub/s.txt"} {
		if got, want := readFile(t, filepath.Join(w.dstRepo, f)), readFile(t, filepath.Join(w.srcRepo, f)); got != want {
			t.Errorf("%s is %q on the target, %q on the source", f, got, want)
		}
	}
	for _, f := range []string{"del.txt", "ignored.txt"} {
		if _, err := os.Stat(filepath.Join(w.dstRepo, f)); err == nil {
			t.Errorf("%s exists on the target", f)
		}
	}
	w.noRefs()
	w.src.stagingEmpty()
	w.dst.stagingEmpty()
}

// landed checks the new shell pane: where it is and what it remembers.
func (w *world) landed(pane, dir string) {
	t := w.t
	t.Helper()
	w.dst.srv.Eventually("pane "+pane+" to be in "+dir, func() bool {
		return w.dst.srv.Display(pane, "#{pane_current_path}") == dir
	})
	var h string
	w.dst.srv.Eventually("the scrollback in "+pane, func() bool {
		h = w.dst.history(pane)
		return strings.Contains(h, "MARK-001") && strings.Contains(h, "MARK-150")
	})
	w.dst.answers(pane, "NEW")
}

// viewing checks that the source pane shows the target pane: what is typed
// into one reaches the other.
func (w *world) viewing(srcPane, dstPane string) {
	t := w.t
	t.Helper()
	if !w.src.hasPane(srcPane) {
		t.Fatalf("source pane %s is gone", srcPane)
	}
	w.src.srv.Eventually("source pane to run the viewer", func() bool {
		return w.src.srv.Display(srcPane, "#{pane_current_command}") == "telepane"
	})
	w.dst.waitText(dstPane, "MARK-150")
	w.src.waitText(srcPane, "MARK-150")
	w.src.typeLine(srcPane, "echo VIA-VIEWER-$((6*7))")
	w.dst.waitText(dstPane, "VIA-VIEWER-42")
	w.src.waitText(srcPane, "VIA-VIEWER-42")
}

func TestTeleportShellGit(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(filepath.Join(w.srcRepo, "sub"))
	got := w.ok(w.teleport(pane))
	w.landed(got, filepath.Join(w.dstRepo, "sub"))
	w.moved()
	w.viewing(pane, got)
}

func TestTeleportNewDirectory(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	// A directory with only ignored files won't be created by checkout.
	missing := filepath.Join(w.srcRepo, "empty")
	pane := w.src.markerPane(missing)
	w.refused(w.teleport(pane), "does not contain directory")
	w.untouched()
	w.src.mustHavePane(pane)

	// The same directory can now be supplied by the snapshot.
	writeFile(t, filepath.Join(missing, "new.txt"), "incoming\n")
	got := w.ok(w.teleport(pane))
	w.landed(got, filepath.Join(w.dstRepo, "empty"))
	if got := readFile(t, filepath.Join(w.dstRepo, "empty", "new.txt")); got != "incoming\n" {
		t.Fatalf("new file = %q", got)
	}
	w.noRefs()
}

func TestTeleportDirtyRoundTrip(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	gitOut(t, w.srcRepo, "add", "a.txt")
	staged := gitOut(t, w.srcRepo, "write-tree")
	before := repoState(t, w.srcRepo)
	pane := w.src.shellPane(w.srcRepo)
	w.src.startCodex(pane)
	away := w.ok(w.teleport(pane))
	w.dst.waitText(away, "fakecodex resumed "+sessionUUID)

	// The original checkout still has the same files, with some staged.
	// A further edit must refuse even though the branch and HEAD match.
	w.src, w.dst = w.dst, w.src
	w.srcRepo, w.dstRepo = w.dstRepo, w.srcRepo
	writeFile(t, filepath.Join(w.dstRepo, "a.txt"), "independent change\n")
	w.srcBefore, w.dstBefore = repoState(t, w.srcRepo), repoState(t, w.dstRepo)
	w.dstPanesBefore = len(w.dst.panes())
	w.refused(w.teleport(away), "uncommitted")
	w.untouched()
	w.src.mustHavePane(away)
	if got := readFile(t, filepath.Join(w.dstRepo, "a.txt")); got != "independent change\n" {
		t.Fatalf("target edit overwritten: %q", got)
	}

	writeFile(t, filepath.Join(w.dstRepo, "a.txt"), "a, changed\n")
	back := w.ok(w.teleport(away))
	w.dst.waitText(back, "fakecodex resumed "+sessionUUID+" lines=3 cd="+w.dstRepo)
	if got := repoState(t, w.dstRepo); got != before || gitOut(t, w.dstRepo, "write-tree") != staged {
		t.Fatalf("the original checkout or index changed: before %+v, after %+v", before, got)
	}
	w.noRefs()
	w.src.stagingEmpty()
	w.dst.stagingEmpty()
}

func TestTeleportTypedInThePane(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(filepath.Join(w.srcRepo, "sub"))
	out := filepath.Join(t.TempDir(), "stdout")
	var envs []string
	for _, e := range baseEnv(w.cfg, w.rt) {
		envs = append(envs, quote(e))
	}
	w.src.typeLine(pane, "env "+strings.Join(envs, " ")+" "+quote(telepaneBin)+
		" teleport --addr "+w.src.d.addr()+" --to-addr "+w.dst.d.addr()+" > "+quote(out))
	var got string
	w.dst.srv.Eventually("the command to print the new pane", func() bool {
		b, _ := os.ReadFile(out)
		got = strings.TrimSpace(string(b))
		return paneRe.MatchString(got)
	})
	if !w.dst.hasPane(got) {
		t.Fatalf("pane %s is not on the target: %v", got, w.dst.panes())
	}
	w.landed(got, filepath.Join(w.dstRepo, "sub"))
	w.moved()
	w.viewing(pane, got)
}

func TestTeleportClose(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(w.srcRepo)
	got := w.ok(w.teleport("--close", pane))
	w.landed(got, w.dstRepo)
	w.moved()
	w.src.srv.Eventually("the source pane to be gone", func() bool { return !w.src.hasPane(pane) })
}

func TestTeleportKeep(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(w.srcRepo)
	got := w.ok(w.teleport("--keep", pane))
	w.landed(got, w.dstRepo)
	w.moved()
	w.src.typeLine(pane, "echo STILL-$((1+1))")
	w.src.waitText(pane, "STILL-2")
	if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd == "telepane" {
		t.Fatalf("the kept pane runs %s", cmd)
	}
	if h := w.dst.history(got); strings.Contains(h, "STILL-2") {
		t.Fatalf("the target shows what was typed in the kept pane:\n%s", h)
	}
}

func TestTeleportPlainDirectory(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	srcDir, dstDir := filepath.Join(w.src.home, "plain"), filepath.Join(w.dst.home, "plain")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pane := w.src.markerPane(srcDir)
	got := w.ok(w.teleport(pane))
	w.landed(got, dstDir)
	w.src.stagingEmpty()
	w.dst.stagingEmpty()
	w.viewing(pane, got)
}

func TestTeleportPlainDirectoryMissing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	pane := w.src.markerPane(filepath.Join(w.src.home, "plain"))
	r := w.teleport(pane)
	w.refused(r, filepath.Join(w.dst.home, "plain"))
	w.untouched()
	if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd == "telepane" {
		t.Fatalf("the source pane became a viewer")
	}
	w.src.answers(pane, "SRC")
}

func TestTeleportDirFlag(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("elsewhere/proj")
	pane := w.src.markerPane(filepath.Join(w.srcRepo, "sub"))
	got := w.ok(w.teleport("--dir", filepath.Join(w.dstRepo, "sub"), pane))
	w.landed(got, filepath.Join(w.dstRepo, "sub"))
	w.moved()
	if _, err := os.Stat(filepath.Join(w.dst.home, "proj")); err == nil {
		t.Fatal("the default directory was created on the target")
	}
	w.viewing(pane, got)
}

func TestTeleportRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(w *world) (args []string, want []string, pane string)
	}{
		{"target has uncommitted changes", func(w *world) ([]string, []string, string) {
			writeFile(w.t, filepath.Join(w.dstRepo, "a.txt"), "local edit\n")
			w.dstBefore = repoState(w.t, w.dstRepo)
			pane := w.src.markerPane(w.srcRepo)
			return []string{pane}, []string{"uncommitted"}, pane
		}},
		{"target branch diverged", func(w *world) ([]string, []string, string) {
			writeFile(w.t, filepath.Join(w.dstRepo, "extra.txt"), "only here\n")
			gitOut(w.t, w.dstRepo, "add", "-A")
			gitOut(w.t, w.dstRepo, "commit", "-q", "-m", "extra")
			w.dstBefore = repoState(w.t, w.dstRepo)
			pane := w.src.markerPane(w.srcRepo)
			return []string{pane}, nil, pane
		}},
		{"unsupported program", func(w *world) ([]string, []string, string) {
			pane := w.src.markerPane(w.srcRepo)
			w.src.typeLine(pane, "sleep 600")
			w.src.srv.Eventually("sleep to run", func() bool {
				return w.src.srv.Display(pane, "#{pane_current_command}") == "sleep"
			})
			return []string{pane}, []string{"sleep"}, pane
		}},
		{"no such pane", func(w *world) ([]string, []string, string) {
			return []string{"%99"}, []string{"%99"}, w.src.markerPane(w.srcRepo)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.setupGit("proj")
			args, want, pane := c.setup(w)
			r := w.teleport(args...)
			t.Logf("stderr: %s", r.stderr)
			w.refused(r, want...)
			if !w.src.hasPane(pane) {
				t.Fatalf("source pane %s is gone", pane)
			}
			if c.name == "unsupported program" {
				w.src.srv.Run("send-keys", "-t", pane, "C-c")
			}
			w.untouched()
			if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd == "telepane" {
				t.Fatal("the source pane became a viewer")
			}
			w.src.answers(pane, "SRC")
		})
	}
}

// slug is how Claude Code names the projects directory of a working directory.
func slug(cwd string) string {
	b := []byte(cwd)
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

func transcriptPath(config, cwd string) string {
	return filepath.Join(config, "projects", slug(cwd), sessionUUID+".jsonl")
}

// startClaude runs fakeclaude from the prompt of pane.
func (m *machine) startClaude(pane, config string, flags ...string) {
	m.t.Helper()
	line := "claude " + strings.Join(append(flags, "--session-id", sessionUUID), " ")
	if config != "" {
		line = "CLAUDE_CONFIG_DIR=" + quote(config) + " " + line
	}
	m.typeLine(pane, line)
	m.waitText(pane, "fakeclaude started "+sessionUUID)
}

func (w *world) mkdir(path string) {
	w.t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// resumed waits for the new pane to show the resumed session.
func (w *world) resumed(pane, cwd, config string) {
	w.t.Helper()
	w.dst.waitText(pane, "fakeclaude resumed "+sessionUUID+" lines=2 cwd="+cwd+" config="+config)
}

func TestTeleportClaudeFromPrompt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	srcCfg, dstCfg := filepath.Join(w.src.home, ".cc"), filepath.Join(w.dst.home, ".cc")
	w.mkdir(dstCfg)
	pane := w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, srcCfg)
	got := w.ok(w.teleport(pane))
	w.resumed(got, w.dstRepo, dstCfg)
	if a, b := readFile(t, transcriptPath(srcCfg, w.srcRepo)), readFile(t, transcriptPath(dstCfg, w.dstRepo)); a != b {
		t.Fatalf("transcripts differ: %q vs %q", a, b)
	}
	w.moved()
	// The pane is a shell with the agent running in it, not the agent itself.
	w.dst.srv.Run("send-keys", "-t", got, "C-d")
	w.dst.answers(got, "AFTER")
	if !w.dst.hasPane(got) {
		t.Fatal("the pane closed with the agent")
	}
}

func TestTeleportClaudeAsPaneCommand(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	srcCfg, dstCfg := filepath.Join(w.src.home, ".cc"), filepath.Join(w.dst.home, ".cc")
	w.mkdir(dstCfg)
	pane := w.src.srv.Run("new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "main:",
		"-e", "CLAUDE_CONFIG_DIR="+srcCfg, "-c", w.srcRepo, "--", claudeBin, "--session-id", sessionUUID)
	w.src.waitText(pane, "fakeclaude started "+sessionUUID)
	got := w.ok(w.teleport(pane))
	w.resumed(got, w.dstRepo, dstCfg)
	w.moved()
	if a, b := readFile(t, transcriptPath(srcCfg, w.srcRepo)), readFile(t, transcriptPath(dstCfg, w.dstRepo)); a != b {
		t.Fatalf("transcripts differ: %q vs %q", a, b)
	}
	if cmd := w.dst.srv.Display(got, "#{pane_current_command}"); cmd != "claude" {
		t.Fatalf("the new pane runs %q, not the agent", cmd)
	}
	w.dst.srv.Run("send-keys", "-t", got, "C-d")
	w.dst.srv.Eventually("the pane to close with the agent", func() bool { return !w.dst.hasPane(got) })
}

func TestTeleportClaudeAlreadyOpen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, "")
	other := w.dst.shellPane(w.dstRepo)
	w.dst.startClaude(other, "")
	w.dstPanesBefore = len(w.dst.panes())
	w.refused(w.teleport("--replace-session", pane), "already open")
	w.untouched()
	w.src.mustHavePane(pane)
	w.dst.mustHavePane(other)
}

func TestTeleportClaudeSignedOut(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	profile := filepath.Join(w.dst.home, ".profile")
	writeFile(t, profile, readFile(t, profile)+"export FAKECLAUDE_SIGNED_OUT=1\n")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, "")
	r := w.teleport(pane)
	w.refused(r, "signed out", "/login", "original pane")
	w.dst.waitText(r.stdout, "fakeclaude resumed "+sessionUUID)
	w.src.mustHavePane(pane)
	if got := w.src.srv.Display(pane, "#{pane_current_command}"); got != "claude" {
		t.Fatalf("source runs %q", got)
	}
	w.moved()
}

func TestTeleportClaudeBusy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	srcCfg, dstCfg := filepath.Join(w.src.home, ".cc"), filepath.Join(w.dst.home, ".cc")
	w.mkdir(dstCfg)
	pane := w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, srcCfg, "--busy")
	r := w.teleport(pane)
	w.refused(r, "working")
	w.untouched()
	if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd != "claude" {
		t.Fatalf("the source pane runs %q, not the agent", cmd)
	}
	if _, err := os.Stat(transcriptPath(dstCfg, w.dstRepo)); err == nil {
		t.Fatal("the transcript was copied")
	}
	got := w.ok(w.teleport("--force", pane))
	w.resumed(got, w.dstRepo, dstCfg)
	w.moved()
}

func TestTeleportClaudeDefaultConfig(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	srcCfg, dstCfg := filepath.Join(w.src.home, ".claude"), filepath.Join(w.dst.home, ".claude")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, "")
	if _, err := os.Stat(transcriptPath(srcCfg, w.srcRepo)); err != nil {
		t.Fatalf("fakeclaude did not use the home's .claude: %v", err)
	}
	got := w.ok(w.teleport(pane))
	w.resumed(got, w.dstRepo, dstCfg)
	if a, b := readFile(t, transcriptPath(srcCfg, w.srcRepo)), readFile(t, transcriptPath(dstCfg, w.dstRepo)); a != b {
		t.Fatalf("transcripts differ: %q vs %q", a, b)
	}
	w.moved()
}

// divergedSetup starts the agent on the source, and puts content in the
// target's transcript for the same session.
func divergedSetup(t *testing.T, content func(srcTranscript string) string) (w *world, pane, dstTranscript, srcTranscript string) {
	w = newWorld(t)
	w.setupGit("proj")
	srcCfg, dstCfg := filepath.Join(w.src.home, ".cc"), filepath.Join(w.dst.home, ".cc")
	w.mkdir(dstCfg)
	pane = w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, srcCfg)
	srcTranscript = transcriptPath(srcCfg, w.srcRepo)
	dstTranscript = transcriptPath(dstCfg, w.dstRepo)
	writeFile(t, dstTranscript, content(readFile(t, srcTranscript)))
	return
}

func TestTeleportClaudeDivergedRefusedThenReplaced(t *testing.T) {
	t.Parallel()
	const other = "{\"type\":\"user\",\"message\":\"something else\"}\n"
	w, pane, dstTranscript, srcTranscript := divergedSetup(t, func(string) string { return other })
	r := w.teleport(pane)
	w.refused(r, "--replace-session")
	w.untouched()
	if got := readFile(t, dstTranscript); got != other {
		t.Fatalf("the target transcript was changed to %q", got)
	}
	// --force is for busy panes and other programs, not for conversations.
	r = w.teleport("--force", pane)
	w.refused(r, "--replace-session")
	w.untouched()
	if got := readFile(t, dstTranscript); got != other {
		t.Fatalf("--force changed the target transcript to %q", got)
	}
	if baks, _ := filepath.Glob(dstTranscript + ".*.bak"); len(baks) != 0 {
		t.Fatalf("refused teleports left backups: %v", baks)
	}
	if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd != "claude" {
		t.Fatalf("the source pane runs %q, not the agent", cmd)
	}

	r = w.teleport("--replace-session", pane)
	got := w.ok(r)
	w.resumed(got, w.dstRepo, filepath.Join(w.dst.home, ".cc"))
	if a, b := readFile(t, srcTranscript), readFile(t, dstTranscript); a != b {
		t.Fatalf("transcripts differ: %q vs %q", a, b)
	}
	baks, _ := filepath.Glob(dstTranscript + ".*.bak")
	if len(baks) != 1 {
		t.Fatalf("want one backup next to %s, have %v", dstTranscript, baks)
	}
	if b := readFile(t, baks[0]); b != other {
		t.Fatalf("the backup holds %q, not the old conversation", b)
	}
	if !strings.Contains(r.stderr, baks[0]) {
		t.Fatalf("stderr does not say where the backup is (%s):\n%s", baks[0], r.stderr)
	}
	w.moved()
}

func TestTeleportClaudeTargetTranscriptIsPrefix(t *testing.T) {
	t.Parallel()
	w, pane, dstTranscript, srcTranscript := divergedSetup(t, func(src string) string {
		first, _, _ := strings.Cut(src, "\n")
		return first + "\n"
	})
	got := w.ok(w.teleport(pane))
	w.resumed(got, w.dstRepo, filepath.Join(w.dst.home, ".cc"))
	if a, b := readFile(t, srcTranscript), readFile(t, dstTranscript); a != b {
		t.Fatalf("transcripts differ: %q vs %q", a, b)
	}
	w.moved()
}

// bgJob starts `sleep 600` in the background of the shell in pane and returns
// its process id. It is killed when the test ends.
func (m *machine) bgJob(pane string) int {
	m.t.Helper()
	m.typeLine(pane, "sleep 600 & echo BGPID-$!")
	var pid int
	ok := pollFor(func() bool {
		sub := regexp.MustCompile(`BGPID-(\d+)`).FindStringSubmatch(m.history(pane))
		if sub == nil {
			return false
		}
		pid, _ = strconv.Atoi(sub[1])
		return pid > 0
	})
	if !ok {
		m.t.Fatalf("the background job never started:\n%s", m.history(pane))
	}
	m.t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestTeleportBackgroundJob(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(w.srcRepo)
	pid := w.src.bgJob(pane)
	r := w.teleport(pane)
	w.refused(r, "sleep", "--force")
	w.untouched()
	if !alive(pid) {
		t.Fatal("the background job was killed by a refused teleport")
	}
	w.src.answers(pane, "SRC")
	if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd == "telepane" {
		t.Fatal("the source pane became a viewer")
	}
	got := w.ok(w.teleport("--force", pane))
	w.landed(got, w.dstRepo)
	w.moved()
	w.viewing(pane, got)
}

func TestTeleportSuspendedJob(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(w.srcRepo)
	w.src.typeLine(pane, "sleep 600")
	w.src.srv.Eventually("sleep to run", func() bool {
		return w.src.srv.Display(pane, "#{pane_current_command}") == "sleep"
	})
	w.src.srv.Run("send-keys", "-t", pane, "C-z")
	if !pollFor(func() bool { return strings.Contains(w.src.history(pane), "Stopped") }) {
		t.Skipf("the shell has no job control:\n%s", w.src.history(pane))
	}
	r := w.teleport(pane)
	w.refused(r, "sleep", "--force")
	w.untouched()
	w.src.answers(pane, "SRC")
	got := w.ok(w.teleport("--force", pane))
	w.landed(got, w.dstRepo)
	w.moved()
}

// rpcConn opens a connection to the daemon of m, as the command does.
func (m *machine) rpcConn() *rpcclient.Conn {
	m.t.Helper()
	// The context also bounds the connection, so it lives as long as the test.
	ctx, cancel := context.WithCancel(context.Background())
	m.t.Cleanup(cancel)
	c, err := rpcclient.Dial(ctx, rpcclient.Options{Addr: m.d.addr(), Host: "test", Version: "test"})
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(c.Close)
	return c
}

func (m *machine) export(c *rpcclient.Conn, pane string) wire.TeleportExportResult {
	m.t.Helper()
	var exp wire.TeleportExportResult
	if err := c.Call(wire.MethodTeleportExport, wire.TeleportInspectParams{Pane: pane}, &exp, 2*time.Minute); err != nil {
		m.t.Fatalf("export of %s: %v", pane, err)
	}
	return exp
}

// finish ends an export, with pane when it is to be killed.
func finish(c *rpcclient.Conn, id, pane string, force bool) error {
	return c.Call(wire.MethodTeleportFinish, wire.TeleportFinishParams{ID: id, Pane: pane, Force: force}, nil, 0)
}

// shellPaneReady is a shell pane that has run a command.
func (m *machine) shellPaneReady(dir string) string {
	m.t.Helper()
	pane := m.shellPane(dir)
	m.answers(pane, "READY")
	return pane
}

func (m *machine) mustHavePane(pane string) {
	m.t.Helper()
	if !m.hasPane(pane) {
		m.t.Fatalf("pane %s is gone: %v", pane, m.panes())
	}
}

func wantErr(t *testing.T, err error, sub ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("the request succeeded")
	}
	for _, s := range sub {
		if !strings.Contains(err.Error(), s) {
			t.Fatalf("the error does not mention %q: %v", s, err)
		}
	}
}

func TestTeleportFinishPaneChangedToProgram(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	pane := m.shellPaneReady(filepath.Join(m.home, "work"))
	c := m.rpcConn()
	exp := m.export(c, pane)
	m.typeLine(pane, "sleep 600")
	m.srv.Eventually("sleep to run", func() bool { return m.srv.Display(pane, "#{pane_current_command}") == "sleep" })
	wantErr(t, finish(c, exp.ID, pane, false), "changed")
	m.mustHavePane(pane)
	time.Sleep(300 * time.Millisecond)
	if cmd := m.srv.Display(pane, "#{pane_current_command}"); cmd != "sleep" {
		t.Fatalf("the pane runs %q, not sleep", cmd)
	}
	// The export is still there to be dropped.
	if err := finish(c, exp.ID, "", false); err != nil {
		t.Fatal(err)
	}
	m.stagingEmpty()
}

func TestTeleportFinishDirectoryChanged(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	pane := m.shellPaneReady(filepath.Join(m.home, "work"))
	c := m.rpcConn()
	exp := m.export(c, pane)
	m.typeLine(pane, "cd ..")
	m.srv.Eventually("shell to change directories", func() bool {
		return m.srv.Display(pane, "#{pane_current_path}") == m.home
	})
	wantErr(t, finish(c, exp.ID, pane, false), "directory changed")
	m.answers(pane, "STILLHERE")
	if err := finish(c, exp.ID, "", false); err != nil {
		t.Fatal(err)
	}
	m.stagingEmpty()
}

func TestTeleportFinishConversationWentOn(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	cfg := filepath.Join(m.home, ".cc")
	dir := filepath.Join(m.home, "work")
	pane := m.shellPane(dir)
	m.startClaude(pane, cfg)
	c := m.rpcConn()
	exp := m.export(c, pane)
	if exp.Inspect.Kind != wire.TeleportKindClaude {
		t.Fatalf("exported a %q", exp.Inspect.Kind)
	}
	tr := transcriptPath(cfg, dir)
	f, err := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"type\":\"user\",\"message\":\"one more turn\"}\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	wantErr(t, finish(c, exp.ID, pane, false), "conversation")
	m.mustHavePane(pane)
	if cmd := m.srv.Display(pane, "#{pane_current_command}"); cmd != "claude" {
		t.Fatalf("the pane runs %q, not the agent", cmd)
	}
	if err := finish(c, exp.ID, pane, true); err != nil {
		t.Fatalf("forced finish: %v", err)
	}
	m.srv.Eventually("the pane to be killed", func() bool { return !m.hasPane(pane) })
	m.stagingEmpty()
}

func TestTeleportFinishAgy(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("neither sqlite3 nor python3 installed")
		}
	}
	for _, tc := range []struct{ name, sql string }{
		{"timestamp only", ""},
		{"step changed", "UPDATE steps SET step_payload = 'other' WHERE idx = 1;"},
		{"another step", "INSERT INTO steps VALUES (2, 15, 'another');"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			pane := m.shellPane(filepath.Join(m.home, "work"))
			m.startAgy(pane)
			c := m.rpcConn()
			exp := m.export(c, pane)
			db := filepath.Join(m.home, ".gemini", "antigravity-cli", "conversations", sessionUUID+".db")
			if tc.sql != "" {
				runTeleportSQL(t, db, tc.sql)
			}
			// The checkpoint that follows a snapshot can touch the DB
			// without changing any step. Force a distinct stamp either way.
			then := time.Now().Add(-time.Hour)
			if err := os.Chtimes(db, then, then); err != nil {
				t.Fatal(err)
			}
			err := finish(c, exp.ID, pane, false)
			if tc.sql == "" {
				if err != nil {
					t.Fatal(err)
				}
				m.srv.Eventually("the pane to be gone", func() bool { return !m.hasPane(pane) })
			} else {
				wantErr(t, err, "conversation")
				m.mustHavePane(pane)
				if err := finish(c, exp.ID, "", false); err != nil {
					t.Fatal(err)
				}
			}
			m.stagingEmpty()
		})
	}
}

func TestTeleportFinishWrongPaneOrId(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	a := m.shellPaneReady(filepath.Join(m.home, "a"))
	b := m.shellPaneReady(filepath.Join(m.home, "b"))
	c := m.rpcConn()
	exp := m.export(c, a)
	wantErr(t, finish(c, exp.ID, b, false))
	m.mustHavePane(a)
	m.mustHavePane(b)
	wantErr(t, finish(c, strings.Repeat("0", 32), a, false))
	m.mustHavePane(a)
	wantErr(t, finish(c, "not-an-id", a, false))
	m.mustHavePane(a)
	m.mustHavePane(b)
	if err := finish(c, exp.ID, "", false); err != nil {
		t.Fatal(err)
	}
	m.stagingEmpty()
}

func TestTeleportFinishUnchangedKillsPane(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	pane := m.shellPaneReady(filepath.Join(m.home, "work"))
	c := m.rpcConn()
	exp := m.export(c, pane)
	if err := finish(c, exp.ID, pane, false); err != nil {
		t.Fatal(err)
	}
	m.srv.Eventually("the pane to be gone", func() bool { return !m.hasPane(pane) })
	m.stagingEmpty()
}

func TestTeleportExportDropsRef(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(w.srcRepo)
	c := w.src.rpcConn()
	exp := w.src.export(c, pane)
	if exp.Inspect.Git == nil || exp.Inspect.Git.Snapshot == "" {
		t.Fatalf("the export has no snapshot: %+v", exp.Inspect)
	}
	if refs := gitOut(t, w.srcRepo, "for-each-ref", "refs/telepane"); refs != "" {
		t.Fatalf("the source keeps refs right after the export:\n%s", refs)
	}
	if err := finish(c, exp.ID, "", false); err != nil {
		t.Fatal(err)
	}
	w.untouched()
}

func TestTeleportAgentStartsWrongSession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	const wrong = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	profile := filepath.Join(w.dst.home, ".profile")
	writeFile(t, profile, readFile(t, profile)+"claude() { command claude --session-id "+wrong+"; }\n")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, "")
	r := w.teleport(pane)
	w.refused(r, "original pane", "claude --resume "+sessionUUID)
	w.dst.waitText(r.stdout, "fakeclaude started "+wrong)
	if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd != "claude" {
		t.Fatalf("the source runs %q after a failed resume", cmd)
	}
	w.moved()
}

func TestTeleportAgentDoesNotStart(t *testing.T) {
	t.Parallel()
	w := newWorldWith(t, true)
	w.setupGit("proj")
	srcCfg, dstCfg := filepath.Join(w.src.home, ".cc"), filepath.Join(w.dst.home, ".cc")
	w.mkdir(dstCfg)
	pane := w.src.shellPane(w.srcRepo)
	w.src.startClaude(pane, srcCfg)
	r := w.teleport(pane)
	if r.code == 0 {
		t.Fatalf("teleport succeeded:\n%s", r)
	}
	if !strings.Contains(r.stderr, "claude --resume "+sessionUUID) {
		t.Fatalf("stderr does not say how to resume by hand:\n%s", r.stderr)
	}
	if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd != "claude" {
		t.Fatalf("the source pane runs %q, not the agent", cmd)
	}
	if a, b := readFile(t, transcriptPath(srcCfg, w.srcRepo)), readFile(t, transcriptPath(dstCfg, w.dstRepo)); a != b {
		t.Fatalf("transcripts differ: %q vs %q", a, b)
	}
	if !paneRe.MatchString(r.stdout) || !w.dst.hasPane(r.stdout) {
		t.Fatalf("the new pane %q is not on the target: %v", r.stdout, w.dst.panes())
	}
	w.dst.waitText(r.stdout, "claude: command not found")
	if cmd := w.dst.srv.Display(r.stdout, "#{pane_current_command}"); cmd == "claude" {
		t.Fatal("the agent runs in the new pane")
	}
	w.moved()
}

// gitRefusals are teleports that the git layer of the target refuses.
func TestTeleportGitRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(w *world)
		want  []string
		check func(w *world)
	}{
		{"sparse checkout", func(w *world) {
			gitOut(w.t, w.dstRepo, "sparse-checkout", "set", "sub")
		}, []string{"sparse"}, nil},
		{"sparse checkout by config", func(w *world) {
			gitOut(w.t, w.dstRepo, "config", "core.sparseCheckout", "true")
		}, []string{"sparse"}, nil},
		{"unrelated repository", func(w *world) {
			if err := os.RemoveAll(filepath.Join(w.dstRepo, ".git")); err != nil {
				w.t.Fatal(err)
			}
			gitOut(w.t, w.dstRepo, "init", "-q", "-b", "main")
			gitOut(w.t, w.dstRepo, "config", "user.name", "Tele Port")
			gitOut(w.t, w.dstRepo, "config", "user.email", "tele@example.com")
			gitOut(w.t, w.dstRepo, "config", "commit.gpgsign", "false")
			gitOut(w.t, w.dstRepo, "add", "-A")
			gitOut(w.t, w.dstRepo, "commit", "-q", "-m", "unrelated root")
		}, []string{"no history in common"}, nil},
		{"ignored file in the way of a directory", func(w *world) {
			writeFile(w.t, filepath.Join(w.dstRepo, "gen"), "precious\n")
			writeFile(w.t, filepath.Join(w.dstRepo, ".git", "info", "exclude"), "gen\n")
			writeFile(w.t, filepath.Join(w.srcRepo, "gen", "x"), "x\n")
		}, []string{"gen"}, func(w *world) {
			if got := readFile(w.t, filepath.Join(w.dstRepo, "gen")); got != "precious\n" {
				w.t.Fatalf("the target's file is now %q", got)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.setupGit("proj")
			c.setup(w)
			w.srcBefore, w.dstBefore = repoState(t, w.srcRepo), repoState(t, w.dstRepo)
			pane := w.src.markerPane(w.srcRepo)
			r := w.teleport(pane)
			t.Logf("stderr: %s", r.stderr)
			w.refused(r, c.want...)
			w.untouched()
			if c.check != nil {
				c.check(w)
			}
			if cmd := w.src.srv.Display(pane, "#{pane_current_command}"); cmd == "telepane" {
				t.Fatal("the source pane became a viewer")
			}
			w.src.answers(pane, "SRC")
		})
	}
}

func TestTeleportMissingSession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.markerPane(w.srcRepo)
	r := w.teleport("--session", "nosuchsession", pane)
	w.refused(r, "nosuchsession")
	w.untouched()
	if got := gitOut(t, w.dstRepo, "status", "--porcelain"); got != "" {
		t.Fatalf("the target work tree changed:\n%s", got)
	}
	w.src.answers(pane, "SRC")
}

// setupLocalFleet configures w.cfg and the host caches on both the client and
// the source daemon so that `telepane teleport` can reach both daemons by name
// without Tailscale or explicit --addr / --to-addr flags.
func (w *world) setupLocalFleet(defaultHost string) {
	w.t.Helper()
	cfgBody := "[listen]\naddr = \"127.0.0.1\"\nport = " + strconv.Itoa(w.src.d.port) + "\n"
	if defaultHost != "" {
		cfgBody += "\n[teleport]\ndefault_host = " + strconv.Quote(defaultHost) + "\n"
	}
	writeFile(w.t, w.cfg, cfgBody)
	hf := &fleet.HostFile{Host: "bravo", Addr: w.dst.d.addr(), Connected: true}
	for _, dir := range []string{w.rt, w.src.d.rt} {
		if err := (&fleet.Cache{Dir: dir}).WriteHost(hf); err != nil {
			w.t.Fatal(err)
		}
	}
}

func TestTeleportDefaultHostAndViewerRoundTrip(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupLocalFleet("bravo")

	srcDir := filepath.Join(w.src.home, "roundtrip")
	dstDir := filepath.Join(w.dst.home, "roundtrip")
	w.mkdir(srcDir)
	w.mkdir(dstDir)

	pane := w.src.shellPaneReady(srcDir)
	c := w.src.srv.AttachClient("main", 80, 24)
	_ = c
	win := w.src.srv.Display(pane, "#{window_id}")
	w.src.srv.Run("rename-window", "-t", win, "mywork")
	w.src.srv.Run("select-window", "-t", win)

	// Move local pane using teleport.default_host (no --to, no --addr).
	runInLocalTmux := func(args ...string) result {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, telepaneBin, append([]string{"teleport"}, args...)...)
		cmd.Env = append(w.clientEnv(), "TMUX="+w.src.srv.Target.SocketPath+",1,0")
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		err := cmd.Run()
		r := result{stdout: strings.TrimSpace(so.String()), stderr: se.String()}
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				r.code = ee.ExitCode()
			} else {
				t.Fatal(err)
			}
		}
		return r
	}

	r := runInLocalTmux(pane)
	if r.code != 0 {
		t.Fatalf("default-host teleport failed: %s", r)
	}
	remoteHost, remotePane, ok := strings.Cut(r.stdout, ":")
	if !ok || remoteHost != "bravo" || !paneRe.MatchString(remotePane) {
		t.Fatalf("unexpected stdout %q, want bravo:%%N", r.stdout)
	}
	w.dst.answers(remotePane, "REMOTE")

	// The local pane became a viewer with @telepane_target set to bravo:%N,
	// and the single-pane window was tagged and renamed to mywork@bravo.
	w.src.srv.Eventually("viewer @telepane_target to be set", func() bool {
		out, err := w.src.srv.TryRun("show-options", "-p", "-v", "-t", pane, "@telepane_target")
		return err == nil && strings.TrimSpace(out) == "bravo:"+remotePane
	})
	w.src.srv.Eventually("window @telepane_target and name to be updated", func() bool {
		opt, err := w.src.srv.TryRun("show-options", "-w", "-v", "-t", win, "@telepane_target")
		if err != nil || strings.TrimSpace(opt) != "bravo:"+remotePane {
			return false
		}
		return w.src.srv.Display(win, "#{window_name}") == "mywork@bravo"
	})

	// Teleport the local viewer pane back to this machine by naming the local
	// pane ID (as a tmux keybinding passing #{pane_id} does).
	localHost, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	localHost, _, _ = strings.Cut(localHost, ".")

	r2 := runInLocalTmux("--to", localHost, pane)
	if r2.code != 0 {
		t.Fatalf("round-trip teleport failed: %s", r2)
	}
	_, backPane, ok := strings.Cut(r2.stdout, ":")
	if !ok || !paneRe.MatchString(backPane) {
		t.Fatalf("unexpected round-trip stdout %q", r2.stdout)
	}
	w.src.answers(backPane, "BACK")
	if got := w.src.srv.Display(backPane, "#{pane_current_path}"); got != srcDir {
		t.Fatalf("restored cwd = %q, want %q", got, srcDir)
	}
	// The remote pane was killed and the restored local window was focused.
	w.dst.srv.Eventually("remote pane to be killed", func() bool { return !w.dst.hasPane(remotePane) })
	backWin := w.src.srv.Display(backPane, "#{window_id}")
	w.src.srv.Eventually("restored local window to be focused", func() bool {
		return strings.TrimSpace(w.src.srv.Run("list-clients", "-F", "#{window_id}")) == backWin
	})
}

func TestTeleportPopupEndToEnd(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupLocalFleet("bravo")

	srcDir := filepath.Join(w.src.home, "popwork")
	dstDir := filepath.Join(w.dst.home, "popwork")
	w.mkdir(srcDir)
	w.mkdir(dstDir)

	pane := w.src.shellPaneReady(srcDir)
	win := w.src.srv.Display(pane, "#{window_id}")
	w.src.srv.Run("select-window", "-t", win)
	client := w.src.srv.AttachClient("main", 80, 24)
	w.src.srv.Eventually("client showing shell pane", func() bool {
		return strings.TrimSpace(w.src.srv.Run("list-clients", "-F", "#{pane_id}")) == pane
	})

	// Launch `telepane teleport --popup` with TMUX set and no TMUX_PANE,
	// matching `bind-key T run-shell -b "telepane teleport --popup"`.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, telepaneBin, "teleport", "--popup")
	cmd.Env = append(w.clientEnv(), "TMUX="+w.src.srv.Target.SocketPath+",1,0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("teleport --popup: %v\n%s", err, out)
	}

	// Wait for the popup picker to draw on the client's terminal, then press
	// Enter to accept the pre-selected default host (bravo).
	w.src.srv.Eventually("popup picker to render", func() bool {
		out := client.Output()
		return strings.Contains(out, "bravo") && strings.Contains(out, "default")
	})
	client.Type("\r")

	// The remote machine receives the shell pane and the local pane turns into
	// a viewer pointing at it.
	var remoteTarget string
	w.src.srv.Eventually("pane to teleport via popup", func() bool {
		out, err := w.src.srv.TryRun("show-options", "-p", "-v", "-t", pane, "@telepane_target")
		if err == nil && strings.HasPrefix(strings.TrimSpace(out), "bravo:%") {
			remoteTarget = strings.TrimSpace(out)
			return true
		}
		return false
	})
	_, remotePane, _ := strings.Cut(remoteTarget, ":")
	w.dst.answers(remotePane, "POPUP")
	if got := w.dst.srv.Display(remotePane, "#{pane_current_path}"); got != dstDir {
		t.Fatalf("remote cwd = %q, want %q", got, dstDir)
	}
}

func (m *machine) startCodex(pane string, extra ...string) {
	m.t.Helper()
	cmd := "codex --session-id " + sessionUUID
	if len(extra) > 0 {
		cmd += " " + strings.Join(extra, " ")
	}
	m.typeLine(pane, cmd)
	m.waitText(pane, "fakecodex started "+sessionUUID)
}

func (m *machine) startAgy(pane string, extra ...string) {
	m.t.Helper()
	cmd := "agy --session-id " + sessionUUID
	if len(extra) > 0 {
		cmd += " " + strings.Join(extra, " ")
	}
	m.typeLine(pane, cmd)
	m.waitText(pane, "fakeagy started "+sessionUUID)
}

func TestTeleportCodexFromPrompt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startCodex(pane)

	got := w.ok(w.teleport(pane))
	w.dst.waitText(got, "fakecodex resumed "+sessionUUID+" lines=3 cd="+w.dstRepo+" cwd="+w.dstRepo)
	w.moved()
	// The pane is a shell with codex running in it, not codex as root command.
	w.dst.srv.Run("send-keys", "-t", got, "C-d")
	w.dst.answers(got, "AFTER")
}

func TestTeleportCodexNestedFork(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startCodex(pane)

	const root = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const parent = "cccccccc-dddd-4eee-8fff-000000000000"
	path := func(m *machine, id string) string {
		return filepath.Join(m.home, ".codex", "sessions", "2026", "12", "19", "rollout-2026-12-19T00-00-00-"+id+".jsonl")
	}
	fork := func(id, base, content string) string {
		return fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q,"history_base":{"thread_id":%q,"end_byte_offset":%d}}}`+"\n", id, w.srcRepo, base, len(content))
	}
	base := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q}}`+"\n", root)
	middle := fork(parent, root, base) + "{\"turn\":1}\n"
	writeFile(t, path(w.src, root), base+"{\"later\":true}\n")
	writeFile(t, path(w.src, parent), middle+"{\"later\":true}\n")
	writeFile(t, path(w.src, sessionUUID), fork(sessionUUID, parent, middle))
	// A longer local root must survive unchanged. A shorter parent may
	// advance only if its prefix agrees, even with --replace-session.
	localRoot := base + "{\"local\":true}\n"
	writeFile(t, path(w.dst, root), localRoot)
	writeFile(t, path(w.dst, parent), "{\"unrelated\":true}\n")
	w.refused(w.teleport("--replace-session", pane), "Codex parent")
	w.untouched()
	if got := readFile(t, path(w.dst, parent)); got != "{\"unrelated\":true}\n" {
		t.Fatalf("overwrote a different parent: %s", got)
	}
	writeFile(t, path(w.dst, parent), fork(parent, root, base))
	got := w.ok(w.teleport(pane))
	w.dst.waitText(got, "fakecodex resumed "+sessionUUID+" lines=1")
	if readFile(t, path(w.dst, root)) != localRoot || readFile(t, path(w.dst, parent)) != middle {
		t.Fatal("fork history included a later turn or overwrote a local continuation")
	}
	w.moved()
}

func TestTeleportCodexCustomConfigDir(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	srcCfg, dstCfg := filepath.Join(w.src.home, ".codex.personal"), filepath.Join(w.dst.home, ".codex.personal")
	w.mkdir(srcCfg)
	w.mkdir(dstCfg)
	pane := w.src.shellPane(w.srcRepo)
	w.src.typeLine(pane, "CODEX_HOME="+quote(srcCfg)+" codex --session-id "+sessionUUID)
	w.src.waitText(pane, "fakecodex started "+sessionUUID)

	got := w.ok(w.teleport(pane))
	w.dst.waitText(got, "fakecodex resumed "+sessionUUID+" lines=3 cd="+w.dstRepo+" cwd="+w.dstRepo+" config="+dstCfg)
	w.moved()
}

func TestTeleportCodexBusy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startCodex(pane, "--busy")

	r := w.teleport(pane)
	w.refused(r, "working")
	w.untouched()

	got := w.ok(w.teleport("--force", pane))
	w.dst.waitText(got, "fakecodex resumed "+sessionUUID+" lines=2 cd="+w.dstRepo)
	w.moved()
}

func TestTeleportCodexDivergedRefusedThenReplaced(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startCodex(pane)

	dstRollout := filepath.Join(w.dst.home, ".codex", "sessions", "2026", "12", "19", "rollout-2026-12-19T00-00-00-"+sessionUUID+".jsonl")
	writeFile(t, dstRollout, "{\"different\":true}\n")

	r := w.teleport(pane)
	w.refused(r, "--replace-session")
	w.untouched()

	got := w.ok(w.teleport("--replace-session", pane))
	w.dst.waitText(got, "fakecodex resumed "+sessionUUID+" lines=3 cd="+w.dstRepo)
	w.moved()
}

func TestTeleportAgyFromPrompt(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("neither sqlite3 nor python3 installed")
		}
	}
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startAgy(pane, "--title", "TeleportTest")

	got := w.ok(w.teleport(pane))
	w.dst.waitText(got, `fakeagy resumed `+sessionUUID+` steps=2 cwd=`+w.dstRepo+` ws=file://`+w.dstRepo+` ann=title:"TeleportTest"`)
	w.moved()
	w.dst.srv.Run("send-keys", "-t", got, "C-d")
	w.dst.answers(got, "AFTER")
}

func TestTeleportAgyBusy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("neither sqlite3 nor python3 installed")
		}
	}
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startAgy(pane, "--busy")

	r := w.teleport(pane)
	w.refused(r, "working")
	w.untouched()

	got := w.ok(w.teleport("--force", pane))
	w.dst.waitText(got, "fakeagy resumed "+sessionUUID+" steps=2 cwd="+w.dstRepo)
	w.moved()
}

func runTeleportSQL(t *testing.T, db, sql string) {
	t.Helper()
	var cmd *exec.Cmd
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		cmd = exec.Command(bin, db)
		cmd.Stdin = strings.NewReader(sql)
	} else {
		cmd = exec.Command("python3", "-c", "import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); c.executescript(sys.argv[2]); c.commit(); c.close()", db, sql)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("executing %s: %v\n%s", sql, err, out)
	}
}

func TestTeleportAgyDivergedRefusedThenReplaced(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("neither sqlite3 nor python3 installed")
		}
	}
	w := newWorld(t)
	w.setupGit("proj")
	pane := w.src.shellPane(w.srcRepo)
	w.src.startAgy(pane)

	// Place a diverged SQLite conversation on the target.
	dstDB := filepath.Join(w.dst.home, ".gemini", "antigravity-cli", "conversations", sessionUUID+".db")
	w.mkdir(filepath.Dir(dstDB))
	sql := "CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER NOT NULL DEFAULT 0, step_payload BLOB); INSERT INTO steps VALUES (0, 15, 'other');"
	runTeleportSQL(t, dstDB, sql)

	r := w.teleport(pane)
	w.refused(r, "--replace-session")
	w.untouched()

	got := w.ok(w.teleport("--replace-session", pane))
	w.dst.waitText(got, "fakeagy resumed "+sessionUUID+" steps=2 cwd="+w.dstRepo)
	w.moved()
}
