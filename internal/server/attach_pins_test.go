package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// windowState is everything a restore promises to put back.
func windowState(s *tmuxtest.Server, window string) string {
	layout := s.Display(window, "#{window_layout} zoomed=#{window_zoomed_flag} pin=#{@telepane_pin}")
	opt, _ := s.TryRun("show-options", "-wqv", "-t", window, "window-size")
	panes := s.Run("list-panes", "-t", window, "-F", "#{pane_id} #{pane_width}x#{pane_height} active=#{pane_active}")
	return layout + "\nwindow-size:" + opt + "\n" + panes
}

func waitState(t *testing.T, s *tmuxtest.Server, window, want, desc string) {
	t.Helper()
	var got string
	ok := false
	deadline := time.Now().Add(tmuxtest.Timeout)
	for !ok && time.Now().Before(deadline) {
		if got = windowState(s, window); got == want {
			ok = true
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !ok {
		t.Fatalf("%s: window %s never got back\nwant:\n%s\ngot:\n%s", desc, window, want, got)
	}
}

func pinOf(s *tmuxtest.Server, target string) string { return s.Display(target, "#{@telepane_pin}") }

// splitWindow makes a window of two panes and returns the first, the second
// and the window.
func splitWindow(s *tmuxtest.Server, cmd string) (string, string, string) {
	pane := s.NewWindow(cmd)
	other := s.Run("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", pane, "sleep 600")
	return pane, other, s.Display(pane, "#{window_id}")
}

// holderSizes lists the sizes recorded for every holder of pane.
func holderSizes(p *Pins, pane string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for h := range p.holders {
		if h.pane == pane {
			out = append(out, strconv.Itoa(h.cols)+"x"+strconv.Itoa(h.rows))
		}
	}
	return out
}

// wanted is the size the registry has recorded for the holder of pane, or
// "" when there is none.
func wanted(p *Pins, pane string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for h := range p.holders {
		if h.pane == pane {
			return strconv.Itoa(h.cols) + "x" + strconv.Itoa(h.rows)
		}
	}
	return ""
}

func controlClient(t *testing.T, s *tmuxtest.Server) string {
	t.Helper()
	for line := range strings.SplitSeq(s.Run("list-clients", "-F", "#{client_control_mode} #{client_name}"), "\n") {
		if name, ok := strings.CutPrefix(line, "1 "); ok {
			return name
		}
	}
	t.Fatal("no control client")
	return ""
}

// TestRestoreWithoutControlClient ends sessions whose control client is gone
// before they can unpin: the window must still be put back.
func TestRestoreWithoutControlClient(t *testing.T) {
	t.Run("detached from the host", func(t *testing.T) {
		s := tmuxtest.Start(t)
		pane, _, window := splitWindow(s, "exec sh")
		before := windowState(s, window)
		v := attach(t, s, pane, 50, 12, false)
		tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "50x12" })
		s.Run("detach-client", "-t", controlClient(t, s))
		tmuxtest.Eventually(t, "exit event", func() bool { return len(v.eventsOf(wire.EventExit)) > 0 })
		waitState(t, s, window, before, "after the control client was detached")
	})

	t.Run("session destroyed", func(t *testing.T) {
		s := tmuxtest.Start(t)
		pane := s.NewSession("a", 100, 30, "exec sh")
		s.Run("split-window", "-d", "-t", pane, "sleep 600")
		window := s.Display(pane, "#{window_id}")
		// The window is also linked into another session, so it outlives the
		// session the viewer's control client is attached to.
		s.Run("new-session", "-d", "-s", "b", "sleep 600")
		s.Run("link-window", "-s", window, "-t", "b:")
		before := windowState(s, window)
		v := attach(t, s, pane, 50, 12, false)
		tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "50x12" })
		sess, err := tmuxctl.SessionOf(context.Background(), s.Target, pane)
		if err != nil {
			t.Fatal(err)
		}
		s.Run("kill-session", "-t", sess)
		tmuxtest.Eventually(t, "exit event", func() bool { return len(v.eventsOf(wire.EventExit)) > 0 })
		waitState(t, s, window, before, "after the session was destroyed")
	})
}

// TestReconnectOverlap is a viewer that reconnects while its old session has
// not timed out yet: the old session ending must not undo the new pin.
func TestReconnectOverlap(t *testing.T) {
	s := tmuxtest.Start(t)
	pane, _, window := splitWindow(s, "exec sh")
	before := windowState(s, window)
	old := attach(t, s, pane, 50, 12, false)
	tmuxtest.Eventually(t, "first pin", func() bool { return paneSize(s, pane) == "50x12" })
	cur := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "second pin", func() bool { return paneSize(s, pane) == "60x15" })

	if err := old.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
	// The registry settles the window for the remaining holder; look at where
	// it ends up and that it stays there, not at one instant in between.
	held := func() bool { return paneSize(s, pane) == "60x15" && pinOf(s, pane) != "" }
	tmuxtest.Eventually(t, "the remaining session to keep the pane after the old one ended", held)
	for range 10 {
		time.Sleep(30 * time.Millisecond)
		if !held() {
			t.Fatalf("after the old session ended the pane is %s, pin %q", paneSize(s, pane), pinOf(s, pane))
		}
	}
	// The remaining session still follows its viewer.
	cur.send(&wire.Resize{Cols: 70, Rows: 18})
	tmuxtest.Eventually(t, "resize", func() bool { return paneSize(s, pane) == "70x18" })
	if err := cur.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
	waitState(t, s, window, before, "after the last session ended")
}

// TestSamePaneLastTyperWins has two viewers of different sizes on one pane:
// the pane takes the size of the one that typed last.
func TestSamePaneLastTyperWins(t *testing.T) {
	s := tmuxtest.Start(t)
	pane, _, window := splitWindow(s, "exec sh")
	before := windowState(s, window)
	a := attach(t, s, pane, 50, 12, false)
	tmuxtest.Eventually(t, "a's pin", func() bool { return paneSize(s, pane) == "50x12" })
	b := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "b's pin", func() bool { return paneSize(s, pane) == "60x15" })

	a.send(&wire.Input{Seq: 1, Data: []byte(" ")})
	tmuxtest.Eventually(t, "a's input to take the pane", func() bool { return paneSize(s, pane) == "50x12" })
	b.send(&wire.Input{Seq: 1, Data: []byte(" ")})
	tmuxtest.Eventually(t, "b's input to take the pane", func() bool { return paneSize(s, pane) == "60x15" })
	// A resize of the viewer that does not have the window only records the
	// size; it is used when that viewer next types.
	a.send(&wire.Resize{Cols: 40, Rows: 10})
	tmuxtest.Eventually(t, "a's resize to be recorded", func() bool {
		return slices.Contains(holderSizes(registry(t, s), pane), "40x10")
	})
	if got := paneSize(s, pane); got != "60x15" {
		t.Fatalf("a's resize took the window: %s", got)
	}
	a.send(&wire.Input{Seq: 2, Data: []byte(" ")})
	tmuxtest.Eventually(t, "a's input to take the pane at its new size", func() bool { return paneSize(s, pane) == "40x10" })
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	// The window goes to the viewer that remains.
	tmuxtest.Eventually(t, "b to get the window back", func() bool { return paneSize(s, pane) == "60x15" })
	if err := b.close(); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, window, before, "after both viewers left")
}

// TestTwoPanesOneWindow has two viewers on two panes of one window: the
// window is zoomed on the pane of the viewer that attached or typed last.
func TestTwoPanesOneWindow(t *testing.T) {
	s := tmuxtest.Start(t)
	p1, p2, window := splitWindow(s, "exec sh")
	before := windowState(s, window)
	zoomedOn := func() string {
		return s.Run("list-panes", "-t", window, "-F", "#{pane_id}", "-f", "#{pane_active}") + " " +
			s.Display(window, "#{window_zoomed_flag} #{window_width}x#{window_height}")
	}
	v1 := attach(t, s, p1, 50, 12, false)
	tmuxtest.Eventually(t, "p1 pinned", func() bool { return zoomedOn() == p1+" 1 50x12" })
	v2 := attach(t, s, p2, 60, 15, false)
	tmuxtest.Eventually(t, "p2 pinned", func() bool { return zoomedOn() == p2+" 1 60x15" })
	v1.send(&wire.Input{Seq: 1, Data: []byte(" ")})
	tmuxtest.Eventually(t, "v1's input to take the window", func() bool { return zoomedOn() == p1+" 1 50x12" })
	if err := v1.close(); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "the window to go back to v2", func() bool { return zoomedOn() == p2+" 1 60x15" })
	if err := v2.close(); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, window, before, "after both viewers left")
}

// interceptRunner runs tmux commands against a test server, except those
// that intercept claims.
type interceptRunner struct {
	t         tmuxctl.Target
	mu        sync.Mutex
	intercept func(ctx context.Context, args []string) (string, error, bool)
}

func (r *interceptRunner) Run(ctx context.Context, args ...string) (string, error) {
	r.mu.Lock()
	f := r.intercept
	r.mu.Unlock()
	if f != nil {
		if out, err, ok := f(ctx, args); ok {
			return out, err
		}
	}
	return r.t.Run(ctx, args...)
}

func (r *interceptRunner) set(f func(ctx context.Context, args []string) (string, error, bool)) {
	r.mu.Lock()
	r.intercept = f
	r.mu.Unlock()
}

func newIntercepted(t *testing.T, s *tmuxtest.Server, timeout time.Duration) (*interceptRunner, *Pins) {
	t.Helper()
	r := &interceptRunner{t: s.Target}
	p := NewPins(PinsOptions{Runner: r, Owner: testOwner, Timeout: timeout})
	t.Cleanup(func() {
		r.set(nil)
		ctx, cancel := context.WithTimeout(context.Background(), tmuxtest.Timeout)
		defer cancel()
		if err := p.Close(ctx); err != nil {
			t.Errorf("closing the pin registry: %v", err)
		}
	})
	return r, p
}

func attachPins(t *testing.T, s *tmuxtest.Server, pins *Pins, pane string, cols, rows int) *viewer {
	t.Helper()
	v, _, err := connectPins(t, s, &wire.Hello{
		Kind: wire.KindAttach, Attach: &wire.AttachParams{Pane: pane, Cols: cols, Rows: rows},
	}, pins)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestPinTimeout has tmux run a pin only after the daemon gave up waiting for
// it, as a busy tmux would. Nothing may stay pinned.
func TestPinTimeout(t *testing.T) {
	setTiming(t, &pinCheckInterval, 20*time.Millisecond)
	setTiming(t, &orphanInterval, 20*time.Millisecond)
	setTiming(t, &pinBackoff, time.Hour)
	s := tmuxtest.Start(t)
	pane, _, window := splitWindow(s, "exec sh")
	before := windowState(s, window)

	r, pins := newIntercepted(t, s, 300*time.Millisecond)
	lateCh := make(chan []string, 1)
	r.set(func(ctx context.Context, args []string) (string, error, bool) {
		if !slices.Contains(args, "resize-window") {
			return "", nil, false
		}
		<-ctx.Done()
		select {
		case lateCh <- args:
		default:
		}
		return "", ctx.Err(), true
	})
	v := attachPins(t, s, pins, pane, 50, 12)
	tmuxtest.Eventually(t, "a notice", func() bool { return len(v.eventsOf(wire.EventNotice)) > 0 })
	late := <-lateCh
	waitState(t, s, window, before, "after the timed out pin")

	// Now tmux gets round to the pin.
	s.Run(late...)
	waitState(t, s, window, before, "after the pin ran late")
	// Input during the backoff does not try again.
	v.send(&wire.Input{Seq: 1, Data: []byte("echo hi\r")})
	s.WaitForText(pane, "hi")
	if got := windowState(s, window); got != before {
		t.Fatalf("input during the backoff pinned again:\n%s", got)
	}
}

// TestPinFailureBacksOff checks that a pin that fails is not tried again on
// every key.
func TestPinFailureBacksOff(t *testing.T) {
	setTiming(t, &pinBackoff, time.Hour)
	s := tmuxtest.Start(t)
	pane, _, window := splitWindow(s, "exec sh")
	before := windowState(s, window)
	r, pins := newIntercepted(t, s, tmuxTimeout)
	var mu sync.Mutex
	attempts := 0
	r.set(func(ctx context.Context, args []string) (string, error, bool) {
		if !slices.Contains(args, "resize-window") {
			return "", nil, false
		}
		mu.Lock()
		attempts++
		mu.Unlock()
		return "", errors.New("injected failure"), true
	})
	v := attachPins(t, s, pins, pane, 50, 12)
	tmuxtest.Eventually(t, "a notice", func() bool { return len(v.eventsOf(wire.EventNotice)) > 0 })
	for i := range 20 {
		v.send(&wire.Input{Seq: uint64(i + 1), Data: []byte("x")})
	}
	s.WaitForText(pane, strings.Repeat("x", 20))
	mu.Lock()
	n := attempts
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d pin attempts, want 1", n)
	}
	if got := windowState(s, window); got != before {
		t.Fatalf("window left changed after a failed pin:\n%s", got)
	}
	if got := len(v.eventsOf(wire.EventNotice)); got != 1 {
		t.Fatalf("%d notices, want 1", got)
	}
}

// TestFailedRestoreRetried checks that the janitor keeps trying to restore a
// window until tmux lets it.
func TestFailedRestoreRetried(t *testing.T) {
	setTiming(t, &pinCheckInterval, 20*time.Millisecond)
	setTiming(t, &pinBackoff, 10*time.Millisecond)
	s := tmuxtest.Start(t)
	pane, _, window := splitWindow(s, "exec sh")
	before := windowState(s, window)
	r, pins := newIntercepted(t, s, tmuxTimeout)
	v := attachPins(t, s, pins, pane, 50, 12)
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "50x12" })

	var mu sync.Mutex
	failures := 0
	r.set(func(ctx context.Context, args []string) (string, error, bool) {
		if !slices.Contains(args, "-wu") {
			return "", nil, false
		}
		mu.Lock()
		failures++
		mu.Unlock()
		return "", errors.New("injected failure"), true
	})
	if err := v.close(); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "restores to be retried", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return failures >= 3
	})
	if pinOf(s, window) == "" {
		t.Fatal("the window was released although every restore failed")
	}
	r.set(nil)
	waitState(t, s, window, before, "once tmux lets the restore through")
}

// TestOrphanReleased checks that the janitor releases a window that carries
// this daemon's pin but that nobody holds, and leaves other daemons' pins
// alone.
func TestOrphanReleased(t *testing.T) {
	setTiming(t, &pinCheckInterval, 20*time.Millisecond)
	setTiming(t, &orphanInterval, 20*time.Millisecond)
	s := tmuxtest.Start(t)
	mine, _, wMine := splitWindow(s, "sleep 600")
	theirs, _, wTheirs := splitWindow(s, "sleep 600")
	before := windowState(s, wMine)
	for pane, owner := range map[string]string{mine: testOwner, theirs: "another-daemon"} {
		w, err := tmuxctl.ReadWindow(context.Background(), s.Target, pane)
		if err != nil {
			t.Fatal(err)
		}
		if err := tmuxctl.ApplyPin(context.Background(), s.Target, w, w.State(owner), pane, 40, 10); err != nil {
			t.Fatal(err)
		}
	}
	theirsBefore := windowState(s, wTheirs)
	_ = registry(t, s)
	waitState(t, s, wMine, before, "orphan pin")
	if got := windowState(s, wTheirs); got != theirsBefore {
		t.Fatalf("another daemon's pin was touched:\n%s", got)
	}
}

// TestPaneMovedWhilePinned moves the pinned pane to a window of its own.
func TestPaneMovedWhilePinned(t *testing.T) {
	setTiming(t, &pinCheckInterval, 20*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := s.NewSession("desk", 100, 30, "exec sh")
	s.Run("split-window", "-d", "-t", pane, "sleep 600")
	s.AttachClient("desk", 100, 31)
	window := s.Display(pane, "#{window_id}")
	tmuxtest.Eventually(t, "desk size", func() bool { return s.Display(window, "#{window_width}x#{window_height}") == "100x30" })
	v := attach(t, s, pane, 50, 12, false)
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "50x12" })

	s.Run("break-pane", "-d", "-s", pane)
	moved := s.Display(pane, "#{window_id}")
	if moved == window {
		t.Fatal("break-pane did not move the pane")
	}
	tmuxtest.Eventually(t, "the old window to be restored", func() bool {
		opt, _ := s.TryRun("show-options", "-wqv", "-t", window, "window-size")
		return opt == "" && pinOf(s, window) == "" &&
			s.Display(window, "#{window_zoomed_flag} #{window_width}x#{window_height}") == "0 100x30"
	})
	tmuxtest.Eventually(t, "the pane to keep the viewer's size", func() bool {
		return paneSize(s, pane) == "50x12" && pinOf(s, moved) != ""
	})
	if err := v.close(); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "the new window to be released", func() bool { return pinOf(s, moved) == "" })
}

// TestYieldToGroupedSession has the desk in a session grouped with the one
// the viewer's control client attaches to.
func TestYieldToGroupedSession(t *testing.T) {
	setTiming(t, &pinCheckInterval, 50*time.Millisecond)
	s := tmuxtest.Start(t)
	// Sessions are listed by name, so the viewer's control client attaches to
	// "awork" and the desk is a client of "zdesk" only.
	pane := s.NewSession("awork", 100, 30, "exec sh")
	s.Run("new-session", "-d", "-t", "awork", "-s", "zdesk")
	desk := s.AttachClient("zdesk", 100, 31)
	tmuxtest.Eventually(t, "desk size", func() bool { return paneSize(s, pane) == "100x30" })

	v := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "60x15" })
	pinned := time.Now().Unix()
	tmuxtest.Eventually(t, "the next second", func() bool { return time.Now().Unix() > pinned })
	desk.Type("x")
	tmuxtest.Eventually(t, "the window to go back to the desk", func() bool {
		return paneSize(s, pane) == "100x30" && pinOf(s, pane) == ""
	})
	if err := v.close(); err != nil {
		t.Fatal(err)
	}
}

// TestResizeWhileYielded checks that after yielding to the desk only input
// takes the window back.
func TestResizeWhileYielded(t *testing.T) {
	setTiming(t, &pinCheckInterval, 50*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := s.NewSession("desk", 100, 30, "exec sh")
	desk := s.AttachClient("desk", 100, 31)
	tmuxtest.Eventually(t, "desk size", func() bool { return paneSize(s, pane) == "100x30" })
	v := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "60x15" })
	pinned := time.Now().Unix()
	tmuxtest.Eventually(t, "the next second", func() bool { return time.Now().Unix() > pinned })
	desk.Type("x")
	tmuxtest.Eventually(t, "yield", func() bool { return paneSize(s, pane) == "100x30" && pinOf(s, pane) == "" })

	v.send(&wire.Resize{Cols: 70, Rows: 20})
	tmuxtest.Eventually(t, "the resize to be recorded", func() bool { return wanted(registry(t, s), pane) == "70x20" })
	if got := paneSize(s, pane); got != "100x30" || pinOf(s, pane) != "" {
		t.Fatalf("a resize while yielded pinned the pane: %s", got)
	}
	v.send(&wire.Input{Seq: 1, Data: []byte("y")})
	tmuxtest.Eventually(t, "input to pin at the recorded size", func() bool { return paneSize(s, pane) == "70x20" })
}

// TestInputLeavesCopyMode checks that viewer input reaches the program while
// the pane was left in copy mode on the host.
func TestInputLeavesCopyMode(t *testing.T) {
	s := tmuxtest.Start(t)
	out := filepath.Join(t.TempDir(), "got")
	pane := s.NewWindow("stty raw -echo; echo READY; exec cat > " + out)
	s.WaitForText(pane, "READY")
	v := attach(t, s, pane, 60, 15, false)
	v.waitFrames(1)
	s.Run("copy-mode", "-t", pane)
	v.send(&wire.Input{Seq: 1, Data: []byte("typed")})
	tmuxtest.Eventually(t, "input to reach the program", func() bool {
		got, _ := os.ReadFile(out)
		return string(got) == "typed"
	})
	if got := s.Display(pane, "#{pane_in_mode}"); got != "0" {
		t.Fatal("pane still in copy mode")
	}
}

// TestLargePaste sends a 200 kB paste through a small input queue.
func TestLargePaste(t *testing.T) {
	old := maxQueuedInput
	maxQueuedInput = 8 << 10
	t.Cleanup(func() { maxQueuedInput = old })
	s := tmuxtest.Start(t)
	out := filepath.Join(t.TempDir(), "got")
	pane := s.NewWindow("stty raw -echo; echo READY; exec cat > " + out)
	s.WaitForText(pane, "READY")
	v := attach(t, s, pane, 60, 15, false)
	v.waitFrames(1)
	var want []byte
	for i := range 50 {
		part := bytes.Repeat([]byte{byte('a' + i%26)}, 4000)
		v.send(&wire.Input{Seq: uint64(i + 1), Data: part})
		want = append(want, part...)
	}
	tmuxtest.Eventually(t, "the paste to arrive", func() bool {
		got, _ := os.ReadFile(out)
		return len(got) >= len(want)
	})
	if got, _ := os.ReadFile(out); !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, want %d", len(got), len(want))
	}
}

// TestStalledTmuxTeardown stops the tmux server while a session sends it a
// large input: ending the session must not hang.
func TestStalledTmuxTeardown(t *testing.T) {
	setTiming(t, &tmuxTimeout, 300*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := s.NewWindow("stty raw -echo; exec cat > /dev/null")
	pid, err := strconv.Atoi(s.Display(pane, "#{pid}"))
	if err != nil {
		t.Fatal(err)
	}
	v := attach(t, s, pane, 60, 15, false)
	v.waitFrames(1)
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// Runs before the registry is closed and the server killed.
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
	for i := range 25 {
		v.send(&wire.Input{Seq: uint64(i + 1), Data: bytes.Repeat([]byte("x"), 4000)})
	}
	begin := time.Now()
	_ = v.close()
	if d := time.Since(begin); d > 8*time.Second {
		t.Fatalf("teardown took %v", d)
	}
}

// TestRegistryCloseRestoresEverything closes a registry while holders still
// hold pinned windows, one of which cannot be restored at first.
func TestRegistryCloseRestoresEverything(t *testing.T) {
	setTiming(t, &pinBackoff, 10*time.Millisecond)
	s := tmuxtest.Start(t)
	r := &interceptRunner{t: s.Target}
	pins := NewPins(PinsOptions{Runner: r, Owner: testOwner})
	t.Cleanup(func() { _ = pins.Close(context.Background()) })
	var windows, befores []string
	for range 2 {
		pane, _, window := splitWindow(s, "sleep 600")
		windows, befores = append(windows, window), append(befores, windowState(s, window))
		if err := pins.Hold(pane).Acquire(context.Background(), 40, 10); err != nil {
			t.Fatal(err)
		}
		if got := paneSize(s, pane); got != "40x10" {
			t.Fatalf("pin: %s", got)
		}
	}
	var mu sync.Mutex
	failed := 0
	r.set(func(ctx context.Context, args []string) (string, error, bool) {
		mu.Lock()
		defer mu.Unlock()
		if slices.Contains(args, "-wu") && slices.Contains(args, windows[0]) && failed < 2 {
			failed++
			return "", errors.New("injected failure"), true
		}
		return "", nil, false
	})
	ctx, cancel := context.WithTimeout(context.Background(), tmuxtest.Timeout)
	defer cancel()
	if err := pins.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for i, w := range windows {
		if got := windowState(s, w); got != befores[i] {
			t.Fatalf("window %s after Close:\n%s\nwant:\n%s", w, got, befores[i])
		}
	}
}

// TestShutdownRestoresWindows stops a daemon with a viewer attached.
func TestShutdownRestoresWindows(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane, _, window := splitWindow(srv, "exec sh")
	before := windowState(srv, window)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	_, c := dial(t, r.Addr().String())
	if _, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindAttach,
		Attach: &wire.AttachParams{Pane: pane, Cols: 50, Rows: 12}}); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(srv, pane) == "50x12" })
	r.stop(t)
	if got := windowState(srv, window); got != before {
		t.Fatalf("after shutdown:\n%s\nwant:\n%s", got, before)
	}
}

func TestDeskActivityInOtherWindowDoesNotYield(t *testing.T) {
	setTiming(t, &pinCheckInterval, 50*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := s.NewSession("desk", 100, 30, "exec sh")
	desk := s.AttachClient("desk", 100, 31)
	tmuxtest.Eventually(t, "desk size", func() bool { return paneSize(s, pane) == "100x30" })

	v := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "60x15" })

	// Create and focus a second window in the same session, then type at the desk.
	s.Run("new-window", "-t", "desk:", "exec sh")
	pinned := time.Now().Unix()
	tmuxtest.Eventually(t, "the next second", func() bool { return time.Now().Unix() > pinned })
	desk.Type("x")
	time.Sleep(250 * time.Millisecond)

	if got := paneSize(s, pane); got != "60x15" {
		t.Fatalf("typing in another window unpinned the viewed window: size = %s, want 60x15", got)
	}
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
}

func TestSplitSinglePaneWindowRezooms(t *testing.T) {
	setTiming(t, &pinCheckInterval, 50*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := s.NewSession("solo", 100, 30, "exec sh")
	v := attach(t, s, pane, 50, 12, false)
	tmuxtest.Eventually(t, "initial pin", func() bool { return paneSize(s, pane) == "50x12" })

	// Split the previously single-pane window while held; janitor must zoom it back.
	s.Run("split-window", "-d", "-t", pane, "sleep 600")
	tmuxtest.Eventually(t, "rezoom after split", func() bool {
		return s.Display(pane, "#{window_zoomed_flag}") == "1" && paneSize(s, pane) == "50x12"
	})
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
}

func TestPinsCloseRespectsContext(t *testing.T) {
	setTiming(t, &pinCheckInterval, 10*time.Millisecond)
	inScan := make(chan struct{})
	var once sync.Once
	r := &interceptRunner{}
	r.set(func(ctx context.Context, args []string) (string, error, bool) {
		once.Do(func() { close(inScan) })
		<-ctx.Done()
		return "", ctx.Err(), true
	})
	pins := NewPins(PinsOptions{Runner: r, Owner: testOwner, Timeout: 5 * time.Second})
	<-inScan

	begin := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = pins.Close(ctx)
	if d := time.Since(begin); d > time.Second {
		t.Fatalf("Close took %v, ignored stop cancellation", d)
	}
}
