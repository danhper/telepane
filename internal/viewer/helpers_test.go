package viewer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/wire"
)

const waitFor = 10 * time.Second

// eventually polls cond until it holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitFor)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// fast shortens the timing values for one test.
func fast(t *testing.T) {
	t.Helper()
	type timings struct {
		ping, silence, bmin, bmax, dialErr, age, notice, write  time.Duration
		lagProbe, lagThresh, lagTick                            time.Duration
		predRTT, predShow, predUnderline, predWindow, predGrace time.Duration
		bytes, queue                                            int
	}
	old := timings{
		pingInterval, silenceTimeout, backoffMin, backoffMax, dialErrDelay, inputMaxAge, noticeTTL, writeTimeout,
		lagProbeDelay, lagThreshold, lagTickInterval,
		predictRTTThreshold, predictShowDelay, predictUnderlineDelay, predictShowWindow, predictGraceWindow,
		inputMaxBytes, outQueueLen,
	}
	pingInterval = time.Hour
	silenceTimeout = time.Hour
	backoffMin = time.Millisecond
	backoffMax = 5 * time.Millisecond
	dialErrDelay = time.Hour
	inputMaxAge = 5 * time.Second
	inputMaxBytes = 4096
	noticeTTL = time.Hour
	lagProbeDelay = time.Hour
	lagThreshold = time.Hour
	lagTickInterval = time.Hour
	t.Cleanup(func() {
		pingInterval, silenceTimeout, backoffMin, backoffMax, dialErrDelay = old.ping, old.silence, old.bmin, old.bmax, old.dialErr
		inputMaxAge, noticeTTL, writeTimeout = old.age, old.notice, old.write
		lagProbeDelay, lagThreshold, lagTickInterval = old.lagProbe, old.lagThresh, old.lagTick
		predictRTTThreshold, predictShowDelay, predictUnderlineDelay, predictShowWindow, predictGraceWindow = old.predRTT, old.predShow, old.predUnderline, old.predWindow, old.predGrace
		inputMaxBytes, outQueueLen = old.bytes, old.queue
	})
}

// fakeTerm is a Terminal that records what is done to it.
type fakeTerm struct {
	mu       sync.Mutex
	out      bytes.Buffer
	events   []string // "write" and "restore", in order
	cols     int
	rows     int
	rawErr   error
	pr       *io.PipeReader
	pw       *io.PipeWriter
	resized  chan struct{}
	restores int
}

func newFakeTerm(cols, rows int) *fakeTerm {
	pr, pw := io.Pipe()
	return &fakeTerm{cols: cols, rows: rows, pr: pr, pw: pw, resized: make(chan struct{}, 1)}
}

func (f *fakeTerm) Read(p []byte) (int, error) { return f.pr.Read(p) }

func (f *fakeTerm) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out.Write(p)
	f.events = append(f.events, "write:"+string(p))
	return len(p), nil
}

func (f *fakeTerm) Size() (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cols, f.rows, nil
}

func (f *fakeTerm) MakeRaw() (func() error, error) {
	if f.rawErr != nil {
		return nil, f.rawErr
	}
	return func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.restores++
		f.events = append(f.events, "restore")
		return nil
	}, nil
}

func (f *fakeTerm) Resized() <-chan struct{} { return f.resized }

func (f *fakeTerm) setSize(cols, rows int) {
	f.mu.Lock()
	f.cols, f.rows = cols, rows
	f.mu.Unlock()
	select {
	case f.resized <- struct{}{}:
	default:
	}
}

func (f *fakeTerm) output() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Clone(f.out.Bytes())
}

func (f *fakeTerm) type_(t *testing.T, s string) {
	t.Helper()
	if _, err := f.pw.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
}

// checkRestored asserts that the painter was stopped, then the terminal
// restored, exactly once and as the last thing that happened.
func (f *fakeTerm) checkRestored(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.restores != 1 {
		t.Fatalf("terminal restored %d times, want 1", f.restores)
	}
	n := len(f.events)
	if n < 2 || f.events[n-1] != "restore" {
		t.Fatalf("restore is not the last event: %q", f.events)
	}
	last := f.events[n-2]
	if !strings.HasPrefix(last, "write:") || !strings.HasSuffix(last, "\x1b[?1049l") {
		t.Fatalf("painter was not stopped right before restore: %q", last)
	}
	stops := 0
	for _, e := range f.events {
		if strings.HasSuffix(e, "\x1b[?25h\x1b[?7h\x1b[?1049l") {
			stops++
		}
	}
	if stops != 1 {
		t.Fatalf("painter stopped %d times, want 1", stops)
	}
}

// dconn is the daemon's end of one connection.
type dconn struct {
	conn  net.Conn
	wc    *wire.Conn
	hello *wire.Hello
	in    chan wire.Message
}

func (c *dconn) send(t *testing.T, m wire.Message) {
	t.Helper()
	if err := c.wc.Write(m); err != nil {
		t.Fatalf("daemon write %T: %v", m, err)
	}
}

// next returns the next message of type T, skipping others.
func next[T wire.Message](t *testing.T, c *dconn) T {
	t.Helper()
	timeout := time.After(waitFor)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				t.Fatalf("connection closed while waiting for %T", *new(T))
			}
			if v, ok := m.(T); ok {
				return v
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %T", *new(T))
		}
	}
}

// fakeDaemon accepts attach connections on loopback.
type fakeDaemon struct {
	ln     net.Listener
	conns  chan *dconn
	mu     sync.Mutex
	reject string
	wg     sync.WaitGroup
	all    []net.Conn
	// old makes it answer as a daemon from before scrollback existed.
	old bool
}

// oldDaemon makes the fake daemons created from now on answer as a daemon
// from before scrollback existed. startTuned's tune may set it.
var oldDaemon bool

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{ln: ln, conns: make(chan *dconn, 64), old: oldDaemon}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			d.all = append(d.all, c)
			d.mu.Unlock()
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		d.mu.Lock()
		for _, c := range d.all {
			c.Close()
		}
		d.mu.Unlock()
		d.wg.Wait()
	})
	return d
}

func (d *fakeDaemon) setReject(reason string) {
	d.mu.Lock()
	d.reject = reason
	d.mu.Unlock()
}

func (d *fakeDaemon) serve(c net.Conn) {
	wc := wire.NewConn(c)
	hello, err := wire.ReadHello(wc)
	if err != nil {
		return
	}
	d.mu.Lock()
	reason := d.reject
	d.mu.Unlock()
	if reason != "" {
		_ = wire.Reject(wc, &wire.HelloAck{Host: "duvel"}, reason)
		c.Close()
		return
	}
	// Like the real daemon, it sends history when asked, unless it plays an
	// older one that does not know how.
	ack := &wire.HelloAck{Host: "duvel"}
	ack.Scrollback = !d.old && hello.Attach != nil && hello.Attach.Scrollback > 0
	if err := wire.Accept(wc, hello, ack); err != nil {
		return
	}
	dc := &dconn{conn: c, wc: wc, hello: hello, in: make(chan wire.Message, 1024)}
	d.conns <- dc
	for {
		m, err := wc.Read()
		if err != nil {
			close(dc.in)
			return
		}
		select {
		case dc.in <- m:
		default:
		}
	}
}

// accept returns the next connection a viewer made.
func (d *fakeDaemon) accept(t *testing.T) *dconn {
	t.Helper()
	select {
	case c := <-d.conns:
		return c
	case <-time.After(waitFor):
		t.Fatal("no connection from the viewer")
		return nil
	}
}

type result struct {
	msg string
	err error
}

// harness runs a viewer against a fake daemon and terminal.
type harness struct {
	t       *testing.T
	term    *fakeTerm
	d       *fakeDaemon
	cancel  context.CancelFunc
	res     chan result
	blocked atomic.Bool
	logs    *logRecorder
	done    bool
	r       result
}

func start(t *testing.T, mod func(*Options)) *harness { return startTuned(t, nil, mod) }

// startTuned is start with tune called after the timings were shortened and
// before the viewer runs, the only time they may be changed.
func startTuned(t *testing.T, tune func(), mod func(*Options)) *harness {
	t.Helper()
	fast(t)
	if tune != nil {
		tune()
	}
	h := &harness{t: t, term: newFakeTerm(40, 10), d: newFakeDaemon(t), res: make(chan result, 1), logs: &logRecorder{}}
	o := Options{
		Addr: h.d.ln.Addr().String(), Pane: "%12", Label: "duvel",
		Host: "here", Version: "test", Term: h.term,
		Logger: slog.New(h.logs),
		Dial: func(ctx context.Context, addr string) (net.Conn, error) {
			if h.blocked.Load() {
				return nil, errors.New("blocked by test")
			}
			return defaultDial(ctx, addr)
		},
	}
	if mod != nil {
		mod(&o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() {
		defer func() {
			if r := recover(); r != nil {
				h.res <- result{err: fmt.Errorf("panic: %v", r)}
			}
		}()
		msg, err := Run(ctx, o)
		h.res <- result{msg, err}
	}()
	t.Cleanup(func() {
		cancel()
		h.wait()
		_ = h.term.pw.Close()
	})
	return h
}

// wait returns the result of Run.
func (h *harness) wait() result {
	h.t.Helper()
	if h.done {
		return h.r
	}
	select {
	case h.r = <-h.res:
		h.done = true
		return h.r
	case <-time.After(waitFor):
		h.t.Fatal("Run did not return")
		return result{}
	}
}

// logRecorder is a slog.Handler that remembers messages.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
	hook func(msg string)
}

func (l *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecorder) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.msgs = append(l.msgs, r.Message)
	hook := l.hook
	l.mu.Unlock()
	if hook != nil {
		hook(r.Message)
	}
	return nil
}
func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logRecorder) WithGroup(string) slog.Handler      { return l }
func (l *logRecorder) count(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.msgs {
		if m == msg {
			n++
		}
	}
	return n
}

// mkState builds a State of the given size whose rows hold the given text.
func mkState(cols, rows int, lines ...string) *frame.State {
	s := &frame.State{Cols: cols, Rows: rows, Lines: make([][]byte, rows)}
	for i := range s.Lines {
		if i < len(lines) {
			s.Lines[i] = []byte(lines[i])
		}
	}
	s.Cursor = wire.Cursor{X: 1, Y: 0, Visible: true}
	return s
}

// frames turns a sequence of States into frames with ids starting at first.
func frameFor(prev, cur *frame.State, id uint64) *wire.Frame {
	f, _ := frame.Diff(prev, cur)
	f.ID = id
	return &f
}

// reference mimics what the viewer should have written on a terminal of the
// given size.
type reference struct {
	buf bytes.Buffer
	p   *frame.Painter
}

func newReference(t *testing.T, cols, rows int) *reference {
	r := &reference{}
	r.p = frame.NewPainter(&r.buf, cols, rows)
	if err := r.p.Start(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *reference) notice(text string)   { _ = r.p.Notice(text) }
func (r *reference) paint(s *frame.State) { _ = r.p.Paint(s) }

// main makes later paints go to the main screen, as the viewer does for a
// pane that is not on its alternate screen.
func (r *reference) main() { r.p.SetAlt(false) }

// history queues rows for the scrollback, as the viewer does for a frame
// that carries them.
func (r *reference) history(clear bool, rows ...string) {
	r.p.Scrollback(byteRows(rows...), clear)
}

func byteRows(rows ...string) [][]byte {
	out := make([][]byte, len(rows))
	for i, r := range rows {
		out[i] = []byte(r)
	}
	return out
}

// expectOutput waits until the terminal output equals what the reference
// wrote, and fails as soon as it diverges.
func (h *harness) expectOutput(r *reference) {
	h.t.Helper()
	want := r.buf.Bytes()
	deadline := time.Now().Add(waitFor)
	for {
		got := h.term.output()
		if len(got) <= len(want) && bytes.Equal(got, want[:len(got)]) {
			if len(got) == len(want) {
				return
			}
		} else {
			h.t.Fatalf("terminal output diverges from the reference\n got: %q\nwant: %q", got, want)
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out; terminal output\n got: %q\nwant: %q", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *harness) waitOutputContains(s string) {
	h.t.Helper()
	eventually(h.t, "terminal output containing "+s, func() bool {
		return bytes.Contains(h.term.output(), []byte(s))
	})
}
