package server

import (
	"testing"
	"time"
)

func TestPacerFirstFrameGoesAtOnce(t *testing.T) {
	p := newPacer()
	if ok, _ := p.ready(time.Now()); !ok {
		t.Fatal("a fresh pacer must allow the first frame")
	}
}

func TestPacerIdleScreenIsNotHeldBack(t *testing.T) {
	p := newPacer()
	t0 := time.Now()
	p.onSend(1, t0, 100)
	p.onAck(1, t0.Add(40*time.Millisecond))
	// The echo of a keystroke typed 200 ms after the last frame goes out
	// immediately, whatever the round trip is.
	if ok, wait := p.ready(t0.Add(200 * time.Millisecond)); !ok {
		t.Fatalf("not ready, wait %v", wait)
	}
}

func TestPacerIntervalFollowsRoundTrip(t *testing.T) {
	cases := []struct {
		rtt  time.Duration
		want time.Duration
	}{
		{2 * time.Millisecond, minFrameInterval},
		{80 * time.Millisecond, 40 * time.Millisecond},
		{600 * time.Millisecond, maxFrameInterval},
	}
	for _, c := range cases {
		p := newPacer()
		t0 := time.Now()
		p.onSend(1, t0, 100)
		p.onAck(1, t0.Add(c.rtt))
		if got := p.interval(); got != c.want {
			t.Errorf("rtt %v: interval %v, want %v", c.rtt, got, c.want)
		}
		p.onSend(2, t0.Add(c.rtt), 100)
		ok, wait := p.ready(t0.Add(c.rtt + c.want/2))
		if ok || wait != c.want-c.want/2 {
			t.Errorf("rtt %v: ready=%v wait=%v halfway through the interval", c.rtt, ok, wait)
		}
		if ok, _ := p.ready(t0.Add(c.rtt + c.want)); !ok {
			t.Errorf("rtt %v: not ready after a full interval", c.rtt)
		}
	}
}

func TestPacerStopsWhenAcksStall(t *testing.T) {
	p := newPacer()
	now := time.Now()
	for id := uint64(1); id <= maxInflight; id++ {
		if ok, _ := p.ready(now); !ok {
			t.Fatalf("frame %d should be allowed", id)
		}
		p.onSend(id, now, 100)
		now = now.Add(time.Second)
	}
	ok, wait := p.ready(now)
	if ok || wait != 0 {
		t.Fatalf("with %d frames unacknowledged: ready=%v wait=%v, want blocked on acks", maxInflight, ok, wait)
	}
	// One cumulative ack frees the window.
	p.onAck(3, now)
	if p.inflight() != 1 {
		t.Fatalf("inflight = %d, want 1", p.inflight())
	}
	if ok, _ := p.ready(now); !ok {
		t.Fatal("should be ready after the ack")
	}
}

func TestPacerSmoothsRoundTrip(t *testing.T) {
	p := newPacer()
	t0 := time.Now()
	p.onSend(1, t0, 100)
	p.onAck(1, t0.Add(80*time.Millisecond))
	if p.srtt != 80*time.Millisecond {
		t.Fatalf("first sample: srtt = %v", p.srtt)
	}
	p.onSend(2, t0, 100)
	p.onAck(2, t0.Add(160*time.Millisecond))
	if p.srtt != 90*time.Millisecond {
		t.Fatalf("second sample: srtt = %v, want 90ms", p.srtt)
	}
}

func TestPacerIgnoresBadAcks(t *testing.T) {
	p := newPacer()
	now := time.Now()
	p.onSend(1, now, 100)
	p.onSend(2, now, 100)
	p.onAck(2, now)
	p.onAck(1, now)  // stale
	p.onAck(99, now) // never sent
	if p.acked != 2 || p.inflight() != 0 {
		t.Fatalf("acked = %d inflight = %d", p.acked, p.inflight())
	}
	if len(p.sent) != 0 {
		t.Fatalf("send times not pruned: %v", p.sent)
	}
}

func TestPacerReferenceIsTheFastestRecentFrame(t *testing.T) {
	p := newPacer()
	if p.ref().ok {
		t.Fatalf("a reference before any acknowledgement: %+v", p.ref())
	}
	now := time.Now()
	id := uint64(0)
	trip := func(rtt time.Duration, wire int) {
		id++
		p.onSend(id, now, wire)
		now = now.Add(rtt)
		p.onAck(id, now)
	}
	trip(80*time.Millisecond, 3000)
	trip(20*time.Millisecond, 150)
	trip(300*time.Millisecond, 9000)
	if got := p.ref(); !got.ok || got.rtt != 20*time.Millisecond || got.wire != 150 {
		t.Fatalf("reference = %+v, want the 150 byte frame that took 20 ms", got)
	}
	// A slow frame at the start of a new period must not become the
	// reference: the period before still counts.
	now = now.Add(refWindow + time.Second)
	trip(300*time.Millisecond, 500)
	if got := p.ref(); got.rtt != 20*time.Millisecond {
		t.Fatalf("reference = %+v right after a period ended, want still the 20 ms frame", got)
	}
	trip(60*time.Millisecond, 700)
	// Two periods on, the path is taken to have changed.
	now = now.Add(refWindow + time.Second)
	trip(70*time.Millisecond, 800)
	if got := p.ref(); got.rtt != 60*time.Millisecond || got.wire != 700 {
		t.Fatalf("reference = %+v, want the 60 ms frame once the old period is forgotten", got)
	}
}
