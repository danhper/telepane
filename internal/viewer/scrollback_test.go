package viewer

import (
	"bytes"
	"testing"

	"github.com/danhper/telepane/internal/wire"
)

// withHistory adds history rows to a frame.
func withHistory(f *wire.Frame, reset bool, rows ...string) *wire.Frame {
	f.History, f.HistoryReset = byteRows(rows...), reset
	return f
}

func TestScrollbackFromFrames(t *testing.T) {
	h := start(t, func(o *Options) { o.Scrollback = 500 })
	c := h.d.accept(t)
	if got := c.hello.Attach.Scrollback; got != 500 {
		t.Fatalf("the hello asks for %d lines of scrollback, want 500", got)
	}

	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	s1 := mkState(40, 10, "three", "four", "$ ")
	s2 := mkState(40, 10, "four", "$ ls", "five")
	s3 := mkState(40, 10, "$ ")
	// The pane is on its main screen, so the terminal is too. The first
	// frame starts the scrollback: nothing of the viewer's is there to drop.
	ref.main()
	ref.history(false, "one", "two")
	ref.paint(s1)
	ref.notice("")
	ref.history(false, "three")
	ref.paint(s2)
	// The remote cleared its history.
	ref.history(true)
	ref.paint(s3)
	ref.history(false, "$ ")
	ref.paint(s3)

	c.send(t, withHistory(frameFor(nil, s1, 1), true, "one", "two"))
	c.send(t, withHistory(frameFor(s1, s2, 2), false, "three"))
	c.send(t, withHistory(frameFor(s2, s3, 3), true))
	// A frame that changes nothing on the screen and only brings history.
	c.send(t, withHistory(frameFor(s3, s3, 4), false, "$ "))
	h.expectOutput(ref)
	if got := next[*wire.Ack](t, c); got.Frame != 1 {
		t.Fatalf("first ack = %d", got.Frame)
	}
	if !bytes.Contains(h.term.output(), []byte("\x1b[3J")) {
		t.Fatal("the scrollback was never cleared")
	}
}

func TestScrollbackFollowsTheAlternateScreen(t *testing.T) {
	h := start(t, func(o *Options) { o.Scrollback = 500 })
	c := h.d.accept(t)
	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	// A full-screen program: stay on the alternate screen, and put the
	// history that came with it behind it.
	editor := mkState(40, 10, "~", "~", "-- INSERT --")
	editor.Modes.Alt = true
	ref.history(false, "earlier")
	ref.paint(editor)
	ref.notice("")
	shell := mkState(40, 10, "$ vi", "$ ")
	ref.main()
	ref.paint(shell)

	c.send(t, withHistory(frameFor(nil, editor, 1), true, "earlier"))
	c.send(t, frameFor(editor, shell, 2))
	h.expectOutput(ref)
}

func TestScrollbackIsReplacedAfterAReconnect(t *testing.T) {
	h := start(t, func(o *Options) { o.Scrollback = 500 })
	c := h.d.accept(t)
	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	s1 := mkState(40, 10, "two", "$ ")
	ref.main()
	ref.history(false, "one")
	ref.paint(s1)
	ref.notice("")
	c.send(t, withHistory(frameFor(nil, s1, 1), true, "one"))
	h.expectOutput(ref)

	// The new connection knows nothing of what this terminal holds: its
	// first frame replaces it.
	c.conn.Close()
	c2 := h.d.accept(t)
	ref.notice("reconnecting to duvel...")
	s2 := mkState(40, 10, "three", "$ ")
	ref.history(true, "one", "two")
	ref.paint(s2)
	ref.notice("")
	c2.send(t, withHistory(frameFor(nil, s2, 1), true, "one", "two"))
	h.expectOutput(ref)
}

func TestNoScrollbackWithoutTheDaemon(t *testing.T) {
	for name, tc := range map[string]struct {
		old   bool
		lines int
	}{
		"a daemon that does not send history": {old: true, lines: 500},
		"scrollback turned off":               {old: false, lines: 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := startTuned(t, func() {
				oldDaemon = tc.old
				t.Cleanup(func() { oldDaemon = false })
			}, func(o *Options) { o.Scrollback = tc.lines })
			c := h.d.accept(t)
			ref := newReference(t, 40, 10)
			ref.notice("connecting to duvel...")
			// Everything stays on the alternate screen, as before.
			s1 := mkState(40, 10, "$ ")
			ref.paint(s1)
			ref.notice("")
			c.send(t, withHistory(frameFor(nil, s1, 1), true, "stray"))
			h.expectOutput(ref)
			h.cancel()
			h.wait()
			h.term.checkRestored(t)
			if bytes.Contains(h.term.output(), []byte("stray")) {
				t.Fatal("history rows were painted although scrollback is off")
			}
		})
	}
}

// A terminal that is resized moves rows of its screen to its scrollback by
// itself. So once the pane was shown, a reset drops the scrollback even if no
// history row was ever sent: rows of the pane can be there all the same.
func TestResetDropsWhatTheTerminalKeptByItself(t *testing.T) {
	h := start(t, func(o *Options) { o.Scrollback = 500 })
	c := h.d.accept(t)
	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	s1 := mkState(40, 10, "$ ")
	ref.main()
	// The pane's history is empty: the first frame starts the scrollback
	// without anything to drop or to add.
	ref.paint(s1)
	ref.notice("")
	// After a resize the daemon starts over. Still no rows, but the
	// terminal may hold some now.
	ref.history(true)
	ref.paint(s1)

	c.send(t, withHistory(frameFor(nil, s1, 1), true))
	c.send(t, withHistory(frameFor(s1, s1, 2), true))
	h.expectOutput(ref)
	if !bytes.Contains(h.term.output(), []byte("\x1b[3J")) {
		t.Fatal("the second reset did not drop the scrollback")
	}
}
