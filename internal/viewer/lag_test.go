package viewer

import (
	"bytes"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

func TestFormatLagNotice(t *testing.T) {
	cases := []struct {
		label   string
		elapsed time.Duration
		want    string
	}{
		{"duvel", 500 * time.Millisecond, "waiting for duvel..."},
		{"duvel", 999 * time.Millisecond, "waiting for duvel..."},
		{"duvel", time.Second, "waiting for duvel (1s)..."},
		{"duvel", 3500 * time.Millisecond, "waiting for duvel (3s)..."},
		{"", 500 * time.Millisecond, "waiting..."},
		{"", 2 * time.Second, "waiting (2s)..."},
	}
	for _, tc := range cases {
		if got := formatLagNotice(tc.label, tc.elapsed); got != tc.want {
			t.Errorf("formatLagNotice(%q, %v) = %q, want %q", tc.label, tc.elapsed, got, tc.want)
		}
	}
}

func TestLagStateLifecycle(t *testing.T) {
	fast(t)
	lagProbeDelay = 200 * time.Millisecond
	lagThreshold = 500 * time.Millisecond
	lagTickInterval = time.Second

	var l lagState
	t0 := time.Unix(1000, 0)

	// Rapid consecutive inputs within inputBucket coalesce into one entry.
	l.noteInput(1, t0)
	l.noteInput(2, t0.Add(10*time.Millisecond))
	if len(l.inputs) != 1 || l.inputs[0].seq != 2 || !l.inputs[0].at.Equal(t0) {
		t.Fatalf("coalesced inputs = %+v", l.inputs)
	}
	l.noteInput(3, t0.Add(50*time.Millisecond))
	if len(l.inputs) != 2 {
		t.Fatalf("inputs len = %d, want 2", len(l.inputs))
	}

	if d, ok := l.nextWake(t0); !ok || d != 200*time.Millisecond {
		t.Fatalf("nextWake(t0) = %v, %v; want 200ms, true", d, ok)
	}
	if l.needsProbe(t0.Add(199 * time.Millisecond)) {
		t.Fatal("needsProbe fired early")
	}
	if !l.needsProbe(t0.Add(200 * time.Millisecond)) {
		t.Fatal("needsProbe did not fire at lagProbeDelay")
	}

	// Recording a Ping covering seq 3 prevents redundant probes.
	p1 := l.nextPingT(t0.Add(200 * time.Millisecond))
	p2 := l.nextPingT(t0.Add(200 * time.Millisecond))
	if p2 <= p1 {
		t.Fatalf("ping timestamps not monotonic: %d <= %d", p2, p1)
	}
	l.notePing(p1, t0.Add(200*time.Millisecond), 3)
	if l.needsProbe(t0.Add(250 * time.Millisecond)) {
		t.Fatal("needsProbe fired again for already-probed input")
	}
	if d, ok := l.nextWake(t0.Add(200 * time.Millisecond)); !ok || d != 300*time.Millisecond {
		t.Fatalf("nextWake(200ms) = %v, %v; want 300ms, true", d, ok)
	}
	// Once past lagThreshold, nextWake lands on the next whole-second tick.
	if d, ok := l.nextWake(t0.Add(500 * time.Millisecond)); !ok || d != 500*time.Millisecond {
		t.Fatalf("nextWake(500ms) = %v, %v; want 500ms, true", d, ok)
	}

	// A Pong for p1 confirms inputs up through seq 3 and clears pending state.
	l.confirmPing(p1)
	if _, ok := l.oldest(); ok {
		t.Fatalf("state still pending after Pong: inputs=%+v pings=%+v", l.inputs, l.pings)
	}
	if _, ok := l.nextWake(t0.Add(600 * time.Millisecond)); ok {
		t.Fatal("nextWake active with empty lagState")
	}
}

func TestLagNoticeOnStalledInputAndClear(t *testing.T) {
	h := startTuned(t, func() {
		lagProbeDelay = 15 * time.Millisecond
		lagThreshold = 40 * time.Millisecond
		lagTickInterval = time.Second
	}, nil)
	c := h.d.accept(t)
	s1 := mkState(40, 10, "prompt")
	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	ref.paint(s1)
	ref.notice("")
	c.send(t, frameFor(nil, s1, 1))
	h.expectOutput(ref)
	next[*wire.Ack](t, c)

	h.term.type_(t, "a")
	in := next[*wire.Input](t, c)
	if in.Seq != 1 {
		t.Fatalf("input seq = %d, want 1", in.Seq)
	}
	// Unconfirmed input triggers a probe Ping, then the waiting notice.
	p := next[*wire.Ping](t, c)
	ref.notice("waiting for duvel...")
	h.expectOutput(ref)

	// Unrelated output from before the input (InputSeq 0) paints without
	// clearing the waiting notice.
	s2 := mkState(40, 10, "prompt", "streaming")
	c.send(t, frameFor(s1, s2, 2))
	next[*wire.Ack](t, c)
	ref.paint(s2)
	h.expectOutput(ref)

	// Confirming the input and answering the probe clears the notice.
	s3 := mkState(40, 10, "prompta", "streaming")
	f3 := frameFor(s2, s3, 3)
	f3.InputSeq = 1
	c.send(t, f3)
	c.send(t, &wire.Pong{T: p.T})
	next[*wire.Ack](t, c)

	ref.paint(s3)
	ref.notice("")
	h.expectOutput(ref)
}

func TestSilentKeystrokeDoesNotShowLagNotice(t *testing.T) {
	h := startTuned(t, func() {
		lagProbeDelay = 15 * time.Millisecond
		lagThreshold = 80 * time.Millisecond
	}, nil)
	c := h.d.accept(t)
	s := mkState(40, 10, "Password:")
	c.send(t, frameFor(nil, s, 1))
	next[*wire.Ack](t, c)

	// Simulate a password prompt: input arrives, no Frame is sent, but the
	// daemon promptly answers the probe Ping.
	h.term.type_(t, "s")
	next[*wire.Input](t, c)
	p := next[*wire.Ping](t, c)
	c.send(t, &wire.Pong{T: p.T})
	eventually(t, "probe pong processed", func() bool { return h.logs.count("round trip") == 1 })

	time.Sleep(2 * lagThreshold)
	if bytes.Contains(h.term.output(), []byte("waiting for duvel")) {
		t.Fatal("silent keystroke on healthy link triggered lag notice")
	}
}

func TestLagNoticeOnStalledPeriodicPing(t *testing.T) {
	h := startTuned(t, func() {
		pingInterval = 80 * time.Millisecond
		lagThreshold = 35 * time.Millisecond
		lagTickInterval = time.Second
	}, func(o *Options) { o.ReadOnly = true })
	c := h.d.accept(t)
	s := mkState(40, 10, "watching")
	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	ref.paint(s)
	ref.notice("")
	c.send(t, frameFor(nil, s, 1))
	h.expectOutput(ref)
	next[*wire.Ack](t, c)

	p := next[*wire.Ping](t, c)
	ref.notice("waiting for duvel...")
	h.expectOutput(ref)

	c.send(t, &wire.Pong{T: p.T})
	ref.notice("")
	h.expectOutput(ref)
}

func TestLagNoticeClearsOnDisconnect(t *testing.T) {
	h := startTuned(t, func() {
		lagProbeDelay = 10 * time.Millisecond
		lagThreshold = 25 * time.Millisecond
	}, nil)
	c := h.d.accept(t)
	s := mkState(40, 10, "prompt")
	c.send(t, frameFor(nil, s, 1))
	next[*wire.Ack](t, c)

	h.term.type_(t, "x")
	next[*wire.Input](t, c)
	h.waitOutputContains("waiting for duvel...")

	// Dropping the connection replaces the lag notice with reconnecting, and
	// reconnecting starts with clean lag state.
	h.block(c)
	h.blocked.Store(false)
	c2 := h.d.accept(t)
	s2 := mkState(40, 10, "back")
	c2.send(t, frameFor(nil, s2, 1))
	next[*wire.Ack](t, c2)

	// Send an event notice to verify no stale lag notice overrides it.
	c2.send(t, &wire.Event{Kind: wire.EventNotice, Text: "fresh"})
	h.waitOutputContains("fresh")
}

func TestLagNoticeOverridesAndRestoresEventNotice(t *testing.T) {
	h := startTuned(t, func() {
		lagProbeDelay = 10 * time.Millisecond
		lagThreshold = 30 * time.Millisecond
	}, nil)
	c := h.d.accept(t)
	s := mkState(40, 10, "prompt")
	ref := newReference(t, 40, 10)
	ref.notice("connecting to duvel...")
	ref.paint(s)
	ref.notice("")
	c.send(t, frameFor(nil, s, 1))
	h.expectOutput(ref)
	next[*wire.Ack](t, c)

	c.send(t, &wire.Event{Kind: wire.EventNotice, Text: "from the daemon"})
	ref.notice("from the daemon")
	h.expectOutput(ref)

	h.term.type_(t, "a")
	next[*wire.Input](t, c)
	p := next[*wire.Ping](t, c)
	ref.notice("waiting for duvel...")
	h.expectOutput(ref)

	c.send(t, &wire.Pong{T: p.T})
	ref.notice("from the daemon")
	h.expectOutput(ref)
}
