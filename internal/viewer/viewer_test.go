package viewer

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/wire"
)

func TestHandshakeAndFrames(t *testing.T) {
	h := start(t, func(o *Options) { o.ReadOnly = true })
	c := h.d.accept(t)
	if c.hello.Kind != wire.KindAttach || c.hello.Host != "here" || c.hello.Version != "test" {
		t.Fatalf("hello = %+v", c.hello)
	}
	a := c.hello.Attach
	if a == nil || a.Pane != "%12" || a.Cols != 40 || a.Rows != 10 || !a.ReadOnly {
		t.Fatalf("attach params = %+v", a)
	}

	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	s1 := mkState(40, 10, "hello", "world")
	s2 := mkState(40, 10, "hello", "there", "\x1b[31mred\x1b[0m")
	s2.Title = "title"
	ref.paint(s1)
	ref.notice("")
	ref.paint(s2)

	c.send(t, frameFor(nil, s1, 1))
	c.send(t, frameFor(s1, s2, 2))
	h.expectOutput(ref)
	if got := next[*wire.Ack](t, c); got.Frame != 1 {
		t.Fatalf("first ack = %d", got.Frame)
	}
	if got := next[*wire.Ack](t, c); got.Frame != 2 {
		t.Fatalf("second ack = %d", got.Frame)
	}
}

func TestInputSeqRestartsAfterReconnect(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	h.term.type_(t, "a")
	h.term.type_(t, "bc")
	for i, want := range []string{"a", "bc"} {
		in := next[*wire.Input](t, c)
		if in.Seq != uint64(i+1) || string(in.Data) != want {
			t.Fatalf("input %d = %+v", i, in)
		}
	}
	c.conn.Close()
	c2 := h.d.accept(t)
	h.term.type_(t, "d")
	in := next[*wire.Input](t, c2)
	if in.Seq != 1 || string(in.Data) != "d" {
		t.Fatalf("input after reconnect = %+v", in)
	}
}

func TestReadOnlyDiscardsInput(t *testing.T) {
	h := start(t, func(o *Options) { o.ReadOnly = true })
	c := h.d.accept(t)
	h.term.type_(t, "abc") // returns once the viewer has read it
	s := mkState(40, 10, "x")
	c.send(t, frameFor(nil, s, 1))
	next[*wire.Ack](t, c)
	for {
		select {
		case m := <-c.in:
			if _, ok := m.(*wire.Input); ok {
				t.Fatal("read-only viewer sent input")
			}
		default:
			return
		}
	}
}

func TestResize(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	s1 := mkState(40, 10, "one", "two")
	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	ref.paint(s1)
	ref.notice("")
	c.send(t, frameFor(nil, s1, 1))
	h.expectOutput(ref)

	h.term.setSize(30, 8)
	rs := next[*wire.Resize](t, c)
	if rs.Cols != 30 || rs.Rows != 8 {
		t.Fatalf("resize = %+v", rs)
	}
	ref.p.Resize(30, 8)
	ref.paint(s1)
	h.expectOutput(ref)

	// An event that leaves the size unchanged sends nothing.
	h.term.setSize(30, 8)
	h.term.setSize(25, 7)
	rs = next[*wire.Resize](t, c)
	if rs.Cols != 25 || rs.Rows != 7 {
		t.Fatalf("resize = %+v", rs)
	}
}

func TestReconnectAfterClose(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	s1 := mkState(40, 10, "first")
	s2 := mkState(40, 10, "second")
	c.send(t, frameFor(nil, s1, 1))
	next[*wire.Ack](t, c)

	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	ref.paint(s1)
	ref.notice("")
	ref.notice("reconnecting to duvel...")
	h.blocked.Store(true)
	c.conn.Close()
	h.expectOutput(ref)

	h.blocked.Store(false)
	c2 := h.d.accept(t)
	if c2.hello.Attach == nil || c2.hello.Attach.Pane != "%12" {
		t.Fatalf("second hello = %+v", c2.hello)
	}
	c2.send(t, frameFor(nil, s2, 1))
	ref.paint(s2)
	ref.notice("")
	h.expectOutput(ref)
	if got := next[*wire.Ack](t, c2); got.Frame != 1 {
		t.Fatalf("ack = %d", got.Frame)
	}
}

func TestBadFrameReconnects(t *testing.T) {
	for name, bad := range map[string]func(s *frame.State) *wire.Frame{
		"incremental first frame": func(s *frame.State) *wire.Frame {
			return &wire.Frame{ID: 1, Cols: 40, Rows: 10}
		},
		"wrong size": func(s *frame.State) *wire.Frame {
			return &wire.Frame{ID: 2, Cols: 20, Rows: 5}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, nil)
			c := h.d.accept(t)
			s := mkState(40, 10, "ok")
			if name == "wrong size" {
				c.send(t, frameFor(nil, s, 1))
				next[*wire.Ack](t, c)
			}
			c.send(t, bad(s))
			c2 := h.d.accept(t)
			h.waitOutputContains("reconnecting to duvel...")
			c2.send(t, frameFor(nil, s, 1))
			if got := next[*wire.Ack](t, c2); got.Frame != 1 {
				t.Fatalf("ack = %d", got.Frame)
			}
		})
	}
}

// block makes the viewer lose its connection and fail to redial.
func (h *harness) block(c *dconn) {
	h.t.Helper()
	h.blocked.Store(true)
	c.conn.Close()
	eventually(h.t, "the viewer to notice the loss", func() bool {
		return strings.Contains(string(h.term.output()), "reconnecting to duvel...")
	})
}

func TestInputWhileDisconnected(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	h.block(c)
	h.term.type_(t, "ab")
	h.term.type_(t, "cd")
	eventually(t, "input queued", func() bool { return h.logs.count("input queued while disconnected") == 2 })
	h.blocked.Store(false)
	c2 := h.d.accept(t)
	for i, want := range []string{"ab", "cd"} {
		in := next[*wire.Input](t, c2)
		if in.Seq != uint64(i+1) || string(in.Data) != want {
			t.Fatalf("input %d = %+v", i, in)
		}
	}
}

func TestOldInputDropped(t *testing.T) {
	h := startTuned(t, func() { inputMaxAge = 30 * time.Millisecond }, nil)
	c := h.d.accept(t)
	h.block(c)
	h.term.type_(t, "old")
	eventually(t, "input queued", func() bool { return h.logs.count("input queued while disconnected") == 1 })
	time.Sleep(2 * inputMaxAge) // the input must age past its limit
	h.blocked.Store(false)
	c2 := h.d.accept(t)
	h.term.type_(t, "new")
	in := next[*wire.Input](t, c2)
	if in.Seq != 1 || string(in.Data) != "new" {
		t.Fatalf("first input = %+v, want only the new one", in)
	}
}

func TestLargeInputDropped(t *testing.T) {
	h := startTuned(t, func() { inputMaxBytes = 8 }, nil)
	c := h.d.accept(t)
	h.block(c)
	h.term.type_(t, strings.Repeat("x", 20))
	eventually(t, "input dropped", func() bool { return h.logs.count("input dropped while disconnected") == 1 })
	h.blocked.Store(false)
	c2 := h.d.accept(t)
	// Wait until the viewer itself counts as connected: input before that is
	// still input typed while disconnected.
	c2.send(t, frameFor(nil, mkState(40, 10), 1))
	next[*wire.Ack](t, c2)
	h.term.type_(t, "ok")
	in := next[*wire.Input](t, c2)
	if in.Seq != 1 || string(in.Data) != "ok" {
		t.Fatalf("first input = %+v, want only the later one", in)
	}
}

func TestSilenceReconnects(t *testing.T) {
	h := startTuned(t, func() { silenceTimeout = 80 * time.Millisecond }, nil)
	h.d.accept(t)
	h.d.accept(t) // the second connection proves the first was dropped
	h.waitOutputContains("reconnecting to duvel...")
}

func TestPingAndPong(t *testing.T) {
	h := startTuned(t, func() { pingInterval = 10 * time.Millisecond }, nil)
	c := h.d.accept(t)
	p := next[*wire.Ping](t, c)
	c.send(t, &wire.Pong{T: p.T})
	eventually(t, "round trip logged", func() bool { return h.logs.count("round trip") == 1 })
	next[*wire.Ping](t, c)
}

func TestRejectionIsFatal(t *testing.T) {
	h := start(t, nil)
	h.d.setReject("no such pane %12")
	r := h.wait()
	if r.err == nil || r.err.Error() != "no such pane %12" {
		t.Fatalf("err = %v", r.err)
	}
	h.term.checkRestored(t)
}

func TestExitEvent(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	c.send(t, &wire.Event{Kind: "future-kind"})
	c.send(t, &wire.Event{Kind: wire.EventExit, Text: "pane closed: %12"})
	r := h.wait()
	if r.err != nil || r.msg != "pane closed: %12" {
		t.Fatalf("result = %+v", r)
	}
	h.term.checkRestored(t)
}

func TestTerminalEOF(t *testing.T) {
	h := start(t, nil)
	h.d.accept(t)
	_ = h.term.pw.Close()
	r := h.wait()
	if r.err != nil || r.msg != "terminal closed" {
		t.Fatalf("result = %+v", r)
	}
	h.term.checkRestored(t)
}

func TestContextCancel(t *testing.T) {
	h := start(t, nil)
	h.d.accept(t)
	h.cancel()
	r := h.wait()
	if r.err != nil || r.msg != "detached" {
		t.Fatalf("result = %+v", r)
	}
	h.term.checkRestored(t)
}

func TestCancelWhileNotConnected(t *testing.T) {
	h := start(t, nil)
	h.blocked.Store(true)
	h.waitOutputContains("connecting to duvel...")
	h.cancel()
	r := h.wait()
	if r.msg != "detached" || r.err != nil {
		t.Fatalf("result = %+v", r)
	}
	h.term.checkRestored(t)
}

func TestNoticeAndBell(t *testing.T) {
	h := startTuned(t, func() { noticeTTL = 20 * time.Millisecond }, nil)
	c := h.d.accept(t)
	s := mkState(40, 10, "x")
	c.send(t, frameFor(nil, s, 1))
	next[*wire.Ack](t, c)

	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	ref.paint(s)
	ref.notice("")
	ref.notice("from the daemon")
	ref.notice("")
	c.send(t, &wire.Event{Kind: wire.EventNotice, Text: "from the daemon"})
	h.expectOutput(ref)

	before := len(h.term.output())
	c.send(t, &wire.Event{Kind: wire.EventBell})
	eventually(t, "bell", func() bool {
		out := h.term.output()
		return len(out) > before && out[len(out)-1] == 7
	})
}

func TestPanicRestoresTerminal(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	h.logs.mu.Lock()
	var once sync.Once
	h.logs.hook = func(msg string) {
		if msg == "frame does not apply" {
			once.Do(func() { panic("boom") })
		}
	}
	h.logs.mu.Unlock()
	c.send(t, &wire.Frame{ID: 1, Cols: 40, Rows: 10}) // not full: does not apply
	r := h.wait()
	if r.err == nil || !strings.Contains(r.err.Error(), "boom") {
		t.Fatalf("result = %+v, want the panic", r)
	}
	h.term.checkRestored(t)
}

// stallConn stops writing on demand, until the write deadline or Close.
type stallConn struct {
	net.Conn
	stalled  atomic.Bool
	closed   chan struct{}
	once     sync.Once
	mu       sync.Mutex
	deadline time.Time
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallConn) Write(p []byte) (int, error) {
	if !c.stalled.Load() {
		return c.Conn.Write(p)
	}
	c.mu.Lock()
	d := time.Until(c.deadline)
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !c.deadline.IsZero() {
		timeout = time.After(d)
	}
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	case <-timeout:
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *stallConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func stallingDial(first *atomic.Pointer[stallConn]) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		c, err := defaultDial(ctx, addr)
		if err != nil {
			return nil, err
		}
		sc := &stallConn{Conn: c, closed: make(chan struct{})}
		first.CompareAndSwap(nil, sc)
		return sc, nil
	}
}

func TestWriteTimeoutDropsConnection(t *testing.T) {
	var first atomic.Pointer[stallConn]
	h := startTuned(t, func() { writeTimeout = 30 * time.Millisecond },
		func(o *Options) { o.Dial = stallingDial(&first) })
	h.d.accept(t)
	first.Load().stalled.Store(true)
	h.term.type_(t, "x")
	h.d.accept(t) // the stalled write failed, so the viewer redialled
}

func TestFullQueueDropsConnection(t *testing.T) {
	var first atomic.Pointer[stallConn]
	h := startTuned(t, func() { outQueueLen, writeTimeout = 2, time.Hour },
		func(o *Options) { o.Dial = stallingDial(&first) })
	h.d.accept(t)
	first.Load().stalled.Store(true)
	for range 10 {
		h.term.type_(t, "x")
	}
	h.d.accept(t)
}

func TestReadOnlyDetach(t *testing.T) {
	for name, key := range map[string]string{"q": "q", "ctrl-c": "\x03"} {
		t.Run(name, func(t *testing.T) {
			h := start(t, func(o *Options) { o.ReadOnly = true })
			c := h.d.accept(t)
			s := mkState(40, 10, "hi")
			s.Modes = wire.Modes{Private: []int{1000, 1006}}
			c.send(t, frameFor(nil, s, 1))
			next[*wire.Ack](t, c)
			if strings.Contains(string(h.term.output()), "\x1b[?1000h") {
				t.Fatal("read-only viewer enabled mouse tracking")
			}
			h.term.type_(t, key)
			r := h.wait()
			if r.err != nil || r.msg != "detached" {
				t.Fatalf("result = %+v, want detached", r)
			}
			h.term.checkRestored(t)
		})
	}
}

func TestCtrlCWhileConnectingDetaches(t *testing.T) {
	h := start(t, nil)
	h.blocked.Store(true)
	h.waitOutputContains("connecting to duvel...")
	h.term.type_(t, "\x03")
	r := h.wait()
	if r.err != nil || r.msg != "detached" {
		t.Fatalf("result = %+v, want detached", r)
	}
	h.term.checkRestored(t)
}

func TestTildeDotDetachAndEscape(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	s := mkState(40, 10, "prompt")
	c.send(t, frameFor(nil, s, 1))
	next[*wire.Ack](t, c)

	// Mid-line "~." and pasted "\n~." are forwarded literally; "~~" sends one "~".
	h.term.type_(t, "a~.")
	in := next[*wire.Input](t, c)
	if string(in.Data) != "a~." {
		t.Fatalf("mid-line input = %q, want a~.", in.Data)
	}
	h.term.type_(t, "\r~~")
	in = next[*wire.Input](t, c)
	if string(in.Data) != "\r~" {
		t.Fatalf("escaped tilde = %q, want \\r~", in.Data)
	}
	h.term.type_(t, "\r~/dir")
	in = next[*wire.Input](t, c)
	if string(in.Data) != "\r~/dir" {
		t.Fatalf("tilde path = %q, want \\r~/dir", in.Data)
	}
	h.term.type_(t, "\x1b[200~\n~.\x1b[201~")
	in = next[*wire.Input](t, c)
	if string(in.Data) != "\x1b[200~\n~.\x1b[201~" {
		t.Fatalf("bracketed paste = %q", in.Data)
	}

	// Enter then "~" then "." across separate reads detaches.
	h.term.type_(t, "\r~")
	in = next[*wire.Input](t, c)
	if string(in.Data) != "\r" {
		t.Fatalf("before held tilde = %q, want \\r", in.Data)
	}
	h.term.type_(t, ".")
	r := h.wait()
	if r.err != nil || r.msg != "detached" {
		t.Fatalf("result = %+v, want detached", r)
	}
	h.term.checkRestored(t)
}

func TestDialErrorShownInNotice(t *testing.T) {
	h := startTuned(t, func() { dialErrDelay = 0 }, nil)
	h.blocked.Store(true)
	h.waitOutputContains("blocked by test")
	h.waitOutputContains("Ctrl-C to quit")
}

func TestTinyTerminalClamped(t *testing.T) {
	h := start(t, func(o *Options) {
		ft := o.Term.(*fakeTerm)
		ft.cols, ft.rows = 1, 0
	})
	c := h.d.accept(t)
	if c.hello.Attach.Cols != minAttachSize || c.hello.Attach.Rows != minAttachSize {
		t.Fatalf("hello size = %dx%d, want %dx%d", c.hello.Attach.Cols, c.hello.Attach.Rows, minAttachSize, minAttachSize)
	}
	c.send(t, frameFor(nil, mkState(2, 2, "x"), 1))
	next[*wire.Ack](t, c)
	h.term.setSize(1, 1)
	rs := next[*wire.Resize](t, c)
	if rs.Cols != minAttachSize || rs.Rows != minAttachSize {
		t.Fatalf("resize = %dx%d, want %dx%d", rs.Cols, rs.Rows, minAttachSize, minAttachSize)
	}
}

func TestDisconnectResetsInputModes(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	s := mkState(40, 10, "tui")
	s.Modes = wire.Modes{Private: []int{1000, 1006}}
	c.send(t, frameFor(nil, s, 1))
	next[*wire.Ack](t, c)
	h.waitOutputContains("\x1b[?1000h")

	h.block(c)
	h.waitOutputContains("\x1b[?1000l")
	h.waitOutputContains("\x1b[?1006l")
}

func TestCroppedMouseOffset(t *testing.T) {
	h := start(t, nil)
	c := h.d.accept(t)
	// Remote pane is 20 rows tall on a 10-row local terminal with cursor at row 15:
	// cropOffset(15, 20, 10) = 6, so local y=2 maps to remote y=8.
	s := mkState(40, 20, "top")
	s.Cursor = wire.Cursor{X: 0, Y: 15, Visible: true}
	s.Modes = wire.Modes{Private: []int{1000, 1006}}
	c.send(t, frameFor(nil, s, 1))
	next[*wire.Ack](t, c)

	h.term.type_(t, "\x1b[<0;5;2M")
	in := next[*wire.Input](t, c)
	if string(in.Data) != "\x1b[<0;5;8M" {
		t.Fatalf("mouse input = %q, want \\x1b[<0;5;8M", in.Data)
	}
}
