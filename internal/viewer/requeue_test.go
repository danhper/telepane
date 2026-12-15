package viewer

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// stallAfterConn lets the first n writes through and then stalls like
// stallConn.
type stallAfterConn struct {
	*stallConn
	writes atomic.Int32
	n      int32
}

func (c *stallAfterConn) Write(p []byte) (int, error) {
	if c.writes.Add(1) > c.n {
		c.stalled.Store(true)
	}
	return c.stallConn.Write(p)
}

// A send that fails while pending input is flushed after a reconnect leaves
// the rest of it pending.
func TestFailedFlushKeepsPendingInput(t *testing.T) {
	var dials atomic.Int32
	var blocked atomic.Bool
	h := startTuned(t, func() { outQueueLen, writeTimeout = 2, time.Hour },
		func(o *Options) {
			o.Dial = func(ctx context.Context, addr string) (net.Conn, error) {
				if blocked.Load() {
					return nil, errors.New("blocked by test")
				}
				c, err := defaultDial(ctx, addr)
				if err != nil {
					return nil, err
				}
				if dials.Add(1) != 2 {
					return c, nil
				}
				// The second connection takes the Hello and nothing after it,
				// so its small queue fills up while the input is flushed.
				return &stallAfterConn{stallConn: &stallConn{Conn: c, closed: make(chan struct{})}, n: 1}, nil
			}
		})
	c := h.d.accept(t)
	blocked.Store(true)
	c.conn.Close()
	eventually(t, "the viewer to notice the loss", func() bool {
		return strings.Contains(string(h.term.output()), "reconnecting to duvel...")
	})
	for _, s := range []string{"a", "b", "c", "d"} {
		h.term.type_(t, s)
	}
	eventually(t, "input queued", func() bool { return h.logs.count("input queued while disconnected") == 4 })
	blocked.Store(false)

	// The second connection fails the flush; later ones may too, since the
	// queue is tiny. Whatever happens, the daemon sees each input once, in
	// order, across all connections.
	var got string
	var last *dconn
	for len(got) < 4 {
		c := h.d.accept(t)
		last = c
	read:
		for len(got) < 4 {
			select {
			case m, ok := <-c.in:
				if !ok {
					break read
				}
				if in, ok := m.(*wire.Input); ok {
					got += string(in.Data)
				}
			case <-time.After(waitFor):
				t.Fatalf("timed out; input so far %q", got)
			}
		}
	}
	if got != "abcd" {
		t.Fatalf("input across connections = %q, want \"abcd\"", got)
	}
	h.term.type_(t, "e")
	for !strings.HasSuffix(got, "e") {
		select {
		case m, ok := <-last.in:
			if !ok {
				t.Fatalf("connection closed; input so far %q", got)
			}
			if in, ok := m.(*wire.Input); ok {
				got += string(in.Data)
			}
		case <-time.After(waitFor):
			t.Fatalf("timed out; input so far %q", got)
		}
	}
	if got != "abcde" {
		t.Fatalf("input = %q, want \"abcde\"", got)
	}
}
