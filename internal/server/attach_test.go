package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// setTiming shortens a package-level timing variable for one test. Sessions
// copy the values when they start, and every session of a test has ended when
// its cleanup runs, so nothing reads the variable while it is restored.
func setTiming(t *testing.T, p *time.Duration, v time.Duration) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// recorded is one frame as the test client applied it.
type recorded struct {
	id    uint64
	seq   uint64
	full  bool
	state *frame.State
	// history is the number of history rows the frame carried.
	history int
	reset   bool
}

// viewer is a minimal client of ServeAttach over loopback TCP: it applies
// frames, and acknowledges them unless told not to.
type viewer struct {
	t    *testing.T
	nc   net.Conn
	conn *wire.Conn
	ack  *wire.HelloAck

	autoAck atomic.Bool

	mu    sync.Mutex
	state *frame.State
	// scrollback is what the frames' history rows add up to.
	scrollback []string
	log        []recorded
	events     []wire.Event
	pongs      []int64
	badErr     error

	readDone chan struct{}
	srvDone  chan error
	cancel   context.CancelFunc
	once     sync.Once
	srvErr   error
}

// connect starts a server side ServeAttach for hello and performs the client
// handshake. When the server rejects the handshake the returned viewer is nil.
func connect(t *testing.T, s *tmuxtest.Server, hello *wire.Hello) (*viewer, *wire.HelloAck, error) {
	t.Helper()
	return connectPins(t, s, hello, registry(t, s))
}

// testOwner is the owner of every pin the tests' registries make.
const testOwner = "test-owner"

var (
	registriesMu sync.Mutex
	registries   = map[*tmuxtest.Server]*Pins{}
)

// registry returns the pin registry shared by every session of the test on
// s, as the daemon shares one between its sessions. It is closed, and must
// leave nothing pinned, when the test ends.
func registry(t *testing.T, s *tmuxtest.Server) *Pins {
	t.Helper()
	registriesMu.Lock()
	defer registriesMu.Unlock()
	if p := registries[s]; p != nil {
		return p
	}
	p := newRegistry(t, s.Target)
	registries[s] = p
	t.Cleanup(func() {
		registriesMu.Lock()
		delete(registries, s)
		registriesMu.Unlock()
	})
	return p
}

// newRegistry makes a registry on r that is closed when the test ends.
func newRegistry(t *testing.T, r tmuxctl.Runner) *Pins {
	t.Helper()
	p := NewPins(PinsOptions{Runner: r, Owner: testOwner})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), tmuxtest.Timeout)
		defer cancel()
		if err := p.Close(ctx); err != nil {
			t.Errorf("closing the pin registry: %v", err)
		}
	})
	return p
}

// connectPins is connect with a given pin registry.
func connectPins(t *testing.T, s *tmuxtest.Server, hello *wire.Hello, pins *Pins) (*viewer, *wire.HelloAck, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	v := &viewer{t: t, cancel: cancel, srvDone: make(chan error, 1), readDone: make(chan struct{})}
	v.autoAck.Store(true)

	go func() {
		nc, err := ln.Accept()
		_ = ln.Close()
		if err != nil {
			v.srvDone <- err
			return
		}
		c := wire.NewConn(nc)
		h, err := wire.ReadHello(c)
		if err != nil {
			_ = nc.Close()
			v.srvDone <- err
			return
		}
		err = ServeAttach(ctx, c, h, AttachOptions{
			Target: s.Target, Host: "testhost", Version: "test", TmuxVersion: "x", Owner: testOwner, Pins: pins,
		})
		c.Close()
		_ = nc.Close()
		v.srvDone <- err
	}()

	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	v.nc = nc
	v.conn = wire.NewConn(nc)
	ack, err := wire.ClientHandshake(v.conn, hello)
	if err != nil {
		_ = nc.Close()
		cancel()
		select {
		case err := <-v.srvDone:
			t.Logf("server side of the rejected handshake: %v", err)
		case <-time.After(5 * time.Second):
			t.Error("server did not return after a rejected handshake")
		}
		return nil, ack, err
	}
	v.ack = ack
	openViewers.Add(1)
	t.Cleanup(func() { _ = v.close() })
	go v.readLoop()
	return v, ack, nil
}

// attach connects a viewer of the given size to pane.
func attach(t *testing.T, s *tmuxtest.Server, pane string, cols, rows int, readOnly bool) *viewer {
	t.Helper()
	v, _, err := connect(t, s, &wire.Hello{
		Kind: wire.KindAttach, Host: "client", Version: "test",
		Attach: &wire.AttachParams{Pane: pane, Cols: cols, Rows: rows, ReadOnly: readOnly},
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	return v
}

func (v *viewer) readLoop() {
	defer close(v.readDone)
	for {
		m, err := v.conn.Read()
		if err != nil {
			return
		}
		switch m := m.(type) {
		case *wire.Frame:
			v.mu.Lock()
			next, err := frame.Apply(v.state, m)
			if err != nil {
				v.badErr = err
				v.mu.Unlock()
				return
			}
			v.state = next
			if m.HistoryReset {
				v.scrollback = nil
			}
			for _, row := range m.History {
				v.scrollback = append(v.scrollback, string(row))
			}
			v.log = append(v.log, recorded{
				id: m.ID, seq: m.InputSeq, full: m.Full, state: next,
				history: len(m.History), reset: m.HistoryReset,
			})
			if want := uint64(len(v.log)); m.ID != want {
				v.badErr = fmt.Errorf("frame id %d, want %d", m.ID, want)
			}
			v.mu.Unlock()
			if v.autoAck.Load() {
				_ = v.conn.Write(&wire.Ack{Frame: m.ID})
			}
		case *wire.Event:
			v.mu.Lock()
			v.events = append(v.events, *m)
			v.mu.Unlock()
		case *wire.Pong:
			v.mu.Lock()
			v.pongs = append(v.pongs, m.T)
			v.mu.Unlock()
		}
	}
}

// close ends the viewer's connection and waits for the server side and the
// reader. It returns what ServeAttach returned.
func (v *viewer) close() error {
	v.once.Do(func() {
		_ = v.nc.Close()
		select {
		case v.srvErr = <-v.srvDone:
		case <-time.After(tmuxtest.Timeout):
			v.t.Error("ServeAttach did not return after the viewer closed")
			buf := make([]byte, 1<<20)
			v.t.Logf("goroutines:\n%s", buf[:runtime.Stack(buf, true)])
			v.srvErr = errors.New("ServeAttach did not return")
		}
		v.cancel()
		<-v.readDone
		v.mu.Lock()
		if v.badErr != nil {
			v.t.Errorf("client saw a bad frame sequence: %v", v.badErr)
		}
		v.mu.Unlock()
		openViewers.Add(-1)
		waitNoReadLoop(v.t)
	})
	return v.srvErr
}

// openViewers counts the viewers of the running test that are not closed.
var openViewers atomic.Int32

// waitNoReadLoop checks that no session reader goroutine outlives its session:
// there are no more of them than open viewers.
func waitNoReadLoop(t *testing.T) {
	t.Helper()
	tmuxtest.Eventually(t, "session reader goroutines to stop", func() bool {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		return bytes.Count(buf, []byte("(*session).readLoop")) <= int(openViewers.Load())
	})
}

func (v *viewer) send(m wire.Message) {
	v.t.Helper()
	if err := v.conn.Write(m); err != nil {
		v.t.Fatalf("send %T: %v", m, err)
	}
}

func (v *viewer) frames() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.log)
}

func (v *viewer) waitFrames(n int) {
	v.t.Helper()
	tmuxtest.Eventually(v.t, fmt.Sprintf("%d frames", n), func() bool { return v.frames() >= n })
}

func (v *viewer) frame(i int) recorded {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.log[i]
}

func (v *viewer) current() *frame.State {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.state
}

func (v *viewer) lastInputSeq() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.log) == 0 {
		return 0
	}
	return v.log[len(v.log)-1].seq
}

func (v *viewer) eventsOf(kind string) []wire.Event {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []wire.Event
	for _, e := range v.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// matches reports whether the client's screen equals what tmux has for pane
// and, when cursor is set, whether the cursor is where tmux has it. Rows are
// compared exactly: both sides come from the same capture-pane call.
func (v *viewer) matches(s *tmuxtest.Server, pane string, cursor bool) bool {
	st := v.current()
	if st == nil {
		return false
	}
	want := s.CaptureRows(pane)
	if len(want) != len(st.Lines) {
		return false
	}
	for y := range want {
		if string(st.Lines[y]) != want[y] {
			return false
		}
	}
	if cursor {
		got := fmt.Sprintf("%d,%d", st.Cursor.X, st.Cursor.Y)
		return got == s.Display(pane, "#{cursor_x},#{cursor_y}")
	}
	return true
}

func (v *viewer) waitMatch(s *tmuxtest.Server, pane string, cursor bool) {
	v.t.Helper()
	var last *frame.State
	ok := false
	deadline := time.Now().Add(tmuxtest.Timeout)
	for time.Now().Before(deadline) {
		if ok = v.matches(s, pane, cursor); ok {
			return
		}
		last = v.current()
		time.Sleep(10 * time.Millisecond)
	}
	var shown []string
	if last != nil {
		for _, l := range last.Lines {
			shown = append(shown, string(l))
		}
	}
	v.t.Fatalf("client screen never matched pane %s\nclient:\n%q\npane:\n%q", pane, shown, s.CaptureRows(pane))
}

// ping sends a Ping and waits for its Pong.
func (v *viewer) ping(n int64) {
	v.t.Helper()
	v.send(&wire.Ping{T: n})
	tmuxtest.Eventually(v.t, "pong", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return slices.Contains(v.pongs, n)
	})
}

func paneSize(s *tmuxtest.Server, pane string) string {
	return s.Display(pane, "#{pane_width}x#{pane_height}")
}

// typeIn types a command line into the interactive shell of pane.
func typeIn(s *tmuxtest.Server, pane, line string) {
	s.Run("send-keys", "-t", pane, "-l", line)
	s.Run("send-keys", "-t", pane, "Enter")
}

func TestFirstFrameAndUpdates(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow("exec sh")
	s.WaitForText(pane, "$")
	v := attach(t, s, pane, 60, 15, false)

	v.waitFrames(1)
	first := v.frame(0)
	if !first.full || first.id != 1 {
		t.Fatalf("first frame: full=%v id=%d, want full frame 1", first.full, first.id)
	}
	if first.state.Cols != 60 || first.state.Rows != 15 {
		t.Fatalf("first frame is %dx%d, want the viewer's 60x15", first.state.Cols, first.state.Rows)
	}
	v.waitMatch(s, pane, true)

	typeIn(s, pane, "seq 1 40")
	s.WaitForText(pane, "40")
	v.waitMatch(s, pane, true)

	typeIn(s, pane, `printf '\033[2J\033[H'`)
	v.waitMatch(s, pane, true)

	typeIn(s, pane, `printf '\033[31mred\033[0m \033[1;38;2;1;2;3mtruecolor\033[0m \033[4:3munder\033[0m\n'`)
	s.WaitForText(pane, "truecolor")
	v.waitMatch(s, pane, true)
	var sawColour bool
	for _, l := range v.current().Lines {
		if bytes.Contains(l, []byte("\x1b[")) {
			sawColour = true
		}
	}
	if !sawColour {
		t.Fatal("no escape sequences reached the client")
	}
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
}

func TestInputOrderAndInputSeq(t *testing.T) {
	s := tmuxtest.Start(t)
	out := filepath.Join(t.TempDir(), "got")
	pane := s.NewWindow("stty raw echo; exec cat > " + out)
	v := attach(t, s, pane, 60, 15, false)
	v.waitFrames(1)

	parts := [][]byte{
		[]byte("hel"), []byte("lo wo"), []byte("rld "), []byte("\xc3\xa9\xe2\x82\xac\x00\x01 "),
		[]byte("\x1b[A "), bytes.Repeat([]byte("0123456789"), 120), []byte("end"),
	}
	var want []byte
	for i, p := range parts {
		v.send(&wire.Input{Seq: uint64(i + 1), Data: p})
		want = append(want, p...)
	}
	last := uint64(len(parts))
	tmuxtest.Eventually(t, "input to reach the program", func() bool {
		got, _ := os.ReadFile(out)
		return bytes.Equal(got, want)
	})
	tmuxtest.Eventually(t, "a frame to report the input", func() bool { return v.lastInputSeq() >= last })
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
}

func TestModesInFrames(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`printf '\033[?1000h\033[?1006h\033[?2004h'; sleep 600`)
	tmuxtest.Eventually(t, "modes to be set", func() bool {
		return strings.Contains(s.Display(pane, "#{pane_private_modes}"), "2004")
	})
	v := attach(t, s, pane, 40, 10, false)
	tmuxtest.Eventually(t, "modes in a frame", func() bool {
		st := v.current()
		return st != nil && slices.Equal(st.Modes.Private, []int{1000, 1006, 2004})
	})
}

func TestSizing(t *testing.T) {
	t.Run("single pane", func(t *testing.T) {
		s := tmuxtest.Start(t)
		pane := s.NewWindow("exec sh")
		before := s.Display(pane, "#{window_layout} #{window_width}x#{window_height}")
		v := attach(t, s, pane, 50, 12, false)
		tmuxtest.Eventually(t, "pane to take the viewer's size", func() bool { return paneSize(s, pane) == "50x12" })
		v.send(&wire.Resize{Cols: 66, Rows: 20})
		tmuxtest.Eventually(t, "pane to follow a resize", func() bool { return paneSize(s, pane) == "66x20" })
		tmuxtest.Eventually(t, "frames at the new size", func() bool {
			st := v.current()
			return st != nil && st.Cols == 66 && st.Rows == 20
		})
		v.waitMatch(s, pane, false)
		if err := v.close(); err != nil {
			t.Fatalf("ServeAttach: %v", err)
		}
		tmuxtest.Eventually(t, "window to be released", func() bool {
			return s.Display(pane, "#{window_layout} #{window_width}x#{window_height}") == before &&
				s.Display(pane, "#{@telepane_pin}") == ""
		})
	})

	t.Run("second pane", func(t *testing.T) {
		s := tmuxtest.Start(t)
		pane := s.NewWindow("exec sh")
		other := s.Run("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", pane, "sleep 600")
		before := s.Display(pane, "#{window_layout}")
		otherBefore := paneSize(s, other)
		v := attach(t, s, pane, 50, 12, false)
		tmuxtest.Eventually(t, "pane to take the viewer's size", func() bool { return paneSize(s, pane) == "50x12" })
		v.waitMatch(s, pane, false)
		if err := v.close(); err != nil {
			t.Fatalf("ServeAttach: %v", err)
		}
		tmuxtest.Eventually(t, "layout to be restored", func() bool {
			return s.Display(pane, "#{window_layout}") == before && paneSize(s, other) == otherBefore &&
				s.Display(pane, "#{window_zoomed_flag}") == "0"
		})
	})
}

func TestReadOnly(t *testing.T) {
	s := tmuxtest.Start(t)
	out := filepath.Join(t.TempDir(), "got")
	pane := s.NewWindow("stty raw echo; exec cat > " + out)
	size := paneSize(s, pane)
	v := attach(t, s, pane, 50, 12, true)
	v.waitFrames(1)
	if st := v.frame(0).state; fmt.Sprintf("%dx%d", st.Cols, st.Rows) != size {
		t.Fatalf("read-only frame is %dx%d, pane is %s", st.Cols, st.Rows, size)
	}
	v.send(&wire.Input{Seq: 1, Data: []byte("typed")})
	v.send(&wire.Resize{Cols: 30, Rows: 8})
	// The reader handles messages in order, so once the pong is back the two
	// above have been dropped.
	v.ping(1)
	if got, _ := os.ReadFile(out); len(got) != 0 {
		t.Fatalf("read-only session delivered input %q", got)
	}
	if got := paneSize(s, pane); got != size {
		t.Fatalf("read-only session resized the pane to %s", got)
	}
	if got := s.Display(pane, "#{@telepane_pin}"); got != "" {
		t.Fatalf("read-only session pinned the window: %s", got)
	}
}

func TestRejects(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow("sleep 600")
	cases := []struct {
		name   string
		attach *wire.AttachParams
		reason string
	}{
		{"missing pane", &wire.AttachParams{Pane: "%9999", Cols: 80, Rows: 24}, "no such pane %9999"},
		{"malformed pane", &wire.AttachParams{Pane: "12", Cols: 80, Rows: 24}, "malformed pane id"},
		{"malformed pane suffix", &wire.AttachParams{Pane: "%1x", Cols: 80, Rows: 24}, "malformed pane id"},
		{"no params", nil, "no pane"},
		{"tiny", &wire.AttachParams{Pane: pane, Cols: 1, Rows: 24}, "bad terminal size"},
		{"huge", &wire.AttachParams{Pane: pane, Cols: 80, Rows: 1001}, "bad terminal size"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, ack, err := connect(t, s, &wire.Hello{Kind: wire.KindAttach, Attach: c.attach})
			if v != nil {
				t.Fatal("handshake was accepted")
			}
			if !errors.Is(err, wire.ErrRejected) {
				t.Fatalf("err = %v, want a rejection", err)
			}
			if !strings.Contains(ack.Error, c.reason) {
				t.Fatalf("reason = %q, want it to contain %q", ack.Error, c.reason)
			}
		})
	}
}

func TestPaneKilled(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow("exec sh")
	v := attach(t, s, pane, 50, 12, false)
	v.waitFrames(1)
	s.Run("kill-pane", "-t", pane)
	tmuxtest.Eventually(t, "exit event", func() bool { return len(v.eventsOf(wire.EventExit)) > 0 })
	if got := v.eventsOf(wire.EventExit)[0].Text; got != "pane closed" {
		t.Fatalf("exit text = %q", got)
	}
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach returned %v, want nil", err)
	}
}

func TestTmuxExited(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow("exec sh")
	v := attach(t, s, pane, 50, 12, false)
	v.waitFrames(1)
	s.Run("kill-server")
	tmuxtest.Eventually(t, "exit event", func() bool { return len(v.eventsOf(wire.EventExit)) > 0 })
	if got := v.eventsOf(wire.EventExit)[0].Text; got != "tmux exited" {
		t.Fatalf("exit text = %q", got)
	}
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach returned %v, want nil", err)
	}
}

func TestContextCancel(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow("exec sh")
	v := attach(t, s, pane, 50, 12, false)
	v.waitFrames(1)
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "50x12" })
	v.cancel()
	select {
	case err := <-v.srvDone:
		v.srvDone <- err
		if err != nil {
			t.Fatalf("ServeAttach returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeAttach did not return after ctx was cancelled")
	}
	tmuxtest.Eventually(t, "window to be released", func() bool {
		return s.Display(pane, "#{@telepane_pin}") == ""
	})
}

func TestSilentViewerTimesOut(t *testing.T) {
	setTiming(t, &silenceTimeout, 300*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := s.NewWindow("exec sh")
	v := attach(t, s, pane, 50, 12, false)
	v.waitFrames(1)
	select {
	case err := <-v.srvDone:
		v.srvDone <- err
		if err == nil {
			t.Fatal("ServeAttach returned nil for a silent viewer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a silent viewer did not time out")
	}
}

func TestPing(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow("exec sh")
	v := attach(t, s, pane, 50, 12, false)
	v.ping(42)
	v.ping(43)
}

// counterOf reads the number the counter program prints in row 0.
func counterOf(row string) int {
	var n int
	if _, err := fmt.Sscanf(row, "COUNT %d", &n); err != nil {
		return -1
	}
	return n
}

func TestLatestStateWins(t *testing.T) {
	s := tmuxtest.Start(t)
	// Each update is a synchronized one, so a frame never shows a number that
	// tmux has only read the first digits of; under load that happened and made
	// a fresh frame look stale.
	pane := s.NewWindow(`i=0; while :; do i=$((i+1)); printf '\033[?2026h\033[H\033[KCOUNT %d\033[?2026l' $i; done`)
	paneCounter := func() int {
		text := s.CaptureText(pane)
		line, _, _ := strings.Cut(text, "\n")
		return counterOf(line)
	}
	tmuxtest.Eventually(t, "counter to run", func() bool { return paneCounter() > 0 })

	v, _, err := connect(t, s, &wire.Hello{
		Kind: wire.KindAttach, Attach: &wire.AttachParams{Pane: pane, Cols: 40, Rows: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	v.autoAck.Store(false)
	v.waitFrames(maxInflight)

	// The pane keeps counting while nothing may be sent.
	at := paneCounter()
	tmuxtest.Eventually(t, "the counter to run on", func() bool { return paneCounter() > at+200 })
	if got := v.frames(); got != maxInflight {
		t.Fatalf("%d frames sent without acknowledgements, want %d", got, maxInflight)
	}
	lastSeen := counterOf(string(v.frame(maxInflight - 1).state.Lines[0]))

	now := paneCounter()
	v.send(&wire.Ack{Frame: maxInflight})
	v.waitFrames(maxInflight + 1)
	got := counterOf(string(v.frame(maxInflight).state.Lines[0]))
	if got < now {
		t.Fatalf("first frame after the pause shows %d, but the pane was already at %d (stale)", got, now)
	}
	if got <= lastSeen {
		t.Fatalf("first frame after the pause shows %d, not past the last one before it (%d)", got, lastSeen)
	}
	if pn := paneCounter(); pn-got > 100000 {
		t.Fatalf("frame shows %d while the pane shows %d", got, pn)
	}

	// With acknowledgements flowing again frames keep coming.
	v.autoAck.Store(true)
	v.send(&wire.Ack{Frame: uint64(v.frames())})
	n := v.frames()
	v.waitFrames(n + 3)
}

func TestSynchronizedOutput(t *testing.T) {
	// The program holds each update open for 80 ms plus the time it takes to
	// start `sleep`, which on a loaded machine is more than the 150 ms after
	// which a capture is taken regardless. Raise that limit so the test checks
	// the waiting, not the machine's speed.
	setTiming(t, &syncMax, 5*time.Second)
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`i=0; while :; do i=$((i+1)); ` +
		`printf '\033[?2026h\033[2J\033[HPART-A'; sleep 0.08; printf '\033[2;1HPART-B %d\033[?2026l' $i; sleep 0.03; done`)
	s.WaitForText(pane, "PART-B")
	v := attach(t, s, pane, 40, 10, false)
	v.waitFrames(14)
	// Pinning resizes the pane, and tmux ends a synchronized update when its
	// pane is resized, so a frame taken right after the resize can show the
	// update half drawn. That is tmux's own state, not a capture taken too
	// early. The pin is applied a moment after the session starts, so skip
	// every frame up to and including the first one at the viewer's size.
	first := -1
	for i := 0; i < v.frames(); i++ {
		if st := v.frame(i).state; st.Cols == 40 && st.Rows == 10 {
			first = i + 1
			break
		}
	}
	if first < 0 || v.frames()-first < 5 {
		t.Fatalf("too few frames at the viewer's size: first at %d of %d", first, v.frames())
	}
	for i := first; i < v.frames(); i++ {
		st := v.frame(i).state
		var rows []string
		for _, l := range st.Lines {
			rows = append(rows, string(l))
		}
		text := strings.Join(rows, "\n")
		if !strings.Contains(text, "PART-A") || !strings.Contains(text, "PART-B") {
			t.Fatalf("frame %d shows a half drawn update:\n%q", i+1, rows)
		}
	}
}

func TestYieldToDesk(t *testing.T) {
	setTiming(t, &pinCheckInterval, 50*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := s.NewSession("desk", 100, 30, "exec sh")
	desk := s.AttachClient("desk", 100, 31)
	tmuxtest.Eventually(t, "desk size", func() bool { return paneSize(s, pane) == "100x30" })

	v := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "pin", func() bool { return paneSize(s, pane) == "60x15" })
	// Activity is compared in whole seconds, strictly later than the viewer's
	// last input: wait for the clock to pass the second of the pin.
	pinned := time.Now().Unix()
	tmuxtest.Eventually(t, "the next second", func() bool { return time.Now().Unix() > pinned })

	desk.Type("x")
	tmuxtest.Eventually(t, "the window to go back to the desk", func() bool { return paneSize(s, pane) == "100x30" })
	v.waitMatch(s, pane, false)
	tmuxtest.Eventually(t, "frames at the desk's size", func() bool {
		st := v.current()
		return st != nil && st.Cols == 100 && st.Rows == 30
	})

	v.send(&wire.Input{Seq: 1, Data: []byte("y")})
	tmuxtest.Eventually(t, "viewer input to pin again", func() bool { return paneSize(s, pane) == "60x15" })
	tmuxtest.Eventually(t, "frames at the viewer's size", func() bool {
		st := v.current()
		return st != nil && st.Cols == 60 && st.Rows == 15
	})
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
	tmuxtest.Eventually(t, "window to be released", func() bool {
		return paneSize(s, pane) == "100x30" && s.Display(pane, "#{@telepane_pin}") == ""
	})
}

func (v *viewer) text() string {
	st := v.current()
	if st == nil {
		return ""
	}
	var b strings.Builder
	for _, l := range st.Lines {
		b.Write(l)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestOutOfRangeAckDoesNotWedge(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewSession("ack", 60, 15, "exec sh")
	v := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "initial frame", func() bool { return v.frames() >= 1 })

	// A bogus future ack must be ignored rather than wedging the pacer.
	v.send(&wire.Ack{Frame: 999999})
	for i := range 8 {
		marker := fmt.Sprintf("MARK-%d", i)
		v.send(&wire.Input{Seq: uint64(i + 1), Data: []byte("echo " + marker + "\n")})
		tmuxtest.Eventually(t, "frame containing "+marker, func() bool {
			return strings.Contains(v.text(), marker)
		})
	}
}

func TestPaneMovedAcrossSessionsKeepsLiveUpdates(t *testing.T) {
	// Disable the slow fallback timer so post-move updates prove the control
	// client reattached to the new session and receives live %output.
	setTiming(t, &fallbackInterval, time.Hour)
	s := tmuxtest.Start(t)
	pane := s.NewSession("src", 60, 15, "exec sh")
	// Keep src alive with a second window when pane's window moves to dst.
	s.Run("new-window", "-d", "-t", "src:", "sleep 600")
	_ = s.NewSession("dst", 60, 15, "exec sh")
	v := attach(t, s, pane, 60, 15, false)
	tmuxtest.Eventually(t, "initial frame", func() bool { return v.frames() >= 1 })

	// Move the window to dst; %window-unlinked triggers a capture that notices
	// snap.SessionID changed and reattaches the control client to dst.
	dstID := s.Display("dst", "#{session_id}")
	s.Run("move-window", "-s", pane, "-t", "dst:")
	tmuxtest.Eventually(t, "control client attached to dst", func() bool {
		out, err := s.TryRun("list-clients", "-t", dstID, "-F", "#{client_control_mode}")
		return err == nil && strings.Contains(out, "1")
	})

	s.Run("send-keys", "-t", pane, "printf 'MOVED-OK\\a\\n'", "Enter")
	tmuxtest.Eventually(t, "live output after session move", func() bool {
		return strings.Contains(v.text(), "MOVED-OK")
	})
	tmuxtest.Eventually(t, "bell after session move", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		for _, ev := range v.events {
			if ev.Kind == wire.EventBell {
				return true
			}
		}
		return false
	})
}
