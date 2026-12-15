package viewer

import (
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/wire"
)

// expectInputs reads Inputs from c and checks data and sequence numbers.
func expectInputs(t *testing.T, c *dconn, want ...string) {
	t.Helper()
	for i, w := range want {
		in := next[*wire.Input](t, c)
		if in.Seq != uint64(i+1) || string(in.Data) != w {
			t.Fatalf("input %d = seq %d %q, want seq %d %q", i, in.Seq, in.Data, i+1, w)
		}
	}
}

// Input still queued for sending when the connection drops is not lost, and
// reaches the next connection once, in order.
func TestQueuedInputSurvivesReconnect(t *testing.T) {
	var first atomic.Pointer[stallConn]
	h := startTuned(t, func() { writeTimeout = time.Hour },
		func(o *Options) { o.Dial = stallingDial(&first) })
	c := h.d.accept(t)
	first.Load().stalled.Store(true) // nothing typed from now on gets out
	h.term.type_(t, "a")
	h.term.type_(t, "b")
	h.term.type_(t, "c")
	h.block(c)
	h.blocked.Store(false)
	c2 := h.d.accept(t)
	expectInputs(t, c2, "a", "b", "c")
	h.term.type_(t, "d")
	in := next[*wire.Input](t, c2)
	if in.Seq != 4 || string(in.Data) != "d" {
		t.Fatalf("after the requeued input: seq %d %q, want 4 \"d\" (a duplicate?)", in.Seq, in.Data)
	}
}

// fakeSession is a session with no loops running, so that a test decides what
// the write side has done.
func fakeSession(t *testing.T, queue int) *session {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	s := &session{
		conn: a, wc: wire.NewConn(a),
		out: make(chan outMsg, queue), stop: make(chan struct{}), writerDone: make(chan struct{}),
		dead: make(chan error, 2), silence: time.NewTimer(time.Hour),
	}
	close(s.writerDone)
	return s
}

func queuedInputs(s *session) (got []string, seqs []uint64) {
	for {
		select {
		case m := <-s.out:
			in := m.m.(*wire.Input)
			got = append(got, string(in.Data))
			seqs = append(seqs, in.Seq)
		default:
			return
		}
	}
}

// A send that fails while pending input is flushed after a reconnect leaves
// the rest of it pending, behind what the failed connection never delivered.
func TestFailedFlushKeepsPendingInput(t *testing.T) {
	fast(t)
	term := newFakeTerm(40, 10)
	v := &viewer{
		o: Options{Label: "duvel", Term: term}, log: slog.New(slog.DiscardHandler),
		p: frame.NewPainter(term, 40, 10), cols: 40, rows: 10,
		runCtx: t.Context(), retry: time.NewTimer(time.Hour), backoff: time.Millisecond,
	}
	defer v.retry.Stop()
	now := time.Now()
	for _, s := range []string{"a", "b", "c", "d"} {
		v.pending = append(v.pending, pendingInput{at: now, data: []byte(s)})
		v.pendingBytes++
	}

	// The queue takes two inputs; the third send finds it full and drops the
	// connection, which hands back what was queued.
	v.sess = fakeSession(t, 2)
	v.flushPending()
	if v.sess != nil {
		t.Fatal("connection survived a full queue")
	}
	var got string
	for _, p := range v.pending {
		got += string(p.data)
	}
	if got != "abcd" || v.pendingBytes != 4 {
		t.Fatalf("pending after the failed flush = %q (%d bytes), want \"abcd\"", got, v.pendingBytes)
	}

	// The next connection takes all of it, in order, numbered from 1.
	s2 := fakeSession(t, 8)
	v.sess = s2
	v.flushPending()
	inputs, seqs := queuedInputs(s2)
	if strings.Join(inputs, "") != "abcd" || seqs[0] != 1 || seqs[3] != 4 {
		t.Fatalf("second flush sent %q seqs %v", inputs, seqs)
	}
	if len(v.pending) != 0 || v.pendingBytes != 0 {
		t.Fatalf("pending not emptied: %d items, %d bytes", len(v.pending), v.pendingBytes)
	}
}

// Input typed while the queue is full is kept too: the send that drops the
// connection must not swallow it.
func TestInputThatFindsFullQueueIsKept(t *testing.T) {
	fast(t)
	term := newFakeTerm(40, 10)
	v := &viewer{
		o: Options{Label: "duvel", Term: term}, log: slog.New(slog.DiscardHandler),
		p: frame.NewPainter(term, 40, 10), cols: 40, rows: 10,
		runCtx: t.Context(), retry: time.NewTimer(time.Hour), backoff: time.Millisecond,
	}
	defer v.retry.Stop()
	v.sess = fakeSession(t, 2)
	for _, s := range []string{"a", "b", "c"} {
		v.onInput([]byte(s))
	}
	if v.sess != nil {
		t.Fatal("connection survived a full queue")
	}
	var got string
	for _, p := range v.pending {
		got += string(p.data)
	}
	if got != "abc" {
		t.Fatalf("pending = %q, want \"abc\"", got)
	}
}
