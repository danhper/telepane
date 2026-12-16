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
	p.onSend(1, t0)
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
		p.onSend(1, t0)
		p.onAck(1, t0.Add(c.rtt))
		if got := p.interval(); got != c.want {
			t.Errorf("rtt %v: interval %v, want %v", c.rtt, got, c.want)
		}
		p.onSend(2, t0.Add(c.rtt))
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
		p.onSend(id, now)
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
	p.onSend(1, t0)
	p.onAck(1, t0.Add(80*time.Millisecond))
	if p.srtt != 80*time.Millisecond {
		t.Fatalf("first sample: srtt = %v", p.srtt)
	}
	p.onSend(2, t0)
	p.onAck(2, t0.Add(160*time.Millisecond))
	if p.srtt != 90*time.Millisecond {
		t.Fatalf("second sample: srtt = %v, want 90ms", p.srtt)
	}
}

func TestPacerIgnoresBadAcks(t *testing.T) {
	p := newPacer()
	now := time.Now()
	p.onSend(1, now)
	p.onSend(2, now)
	p.onAck(2, now)
	p.onAck(1, now)  // stale
	p.onAck(99, now) // never sent
	if p.acked != 2 || p.inflight() != 0 {
		t.Fatalf("acked = %d inflight = %d", p.acked, p.inflight())
	}
	if len(p.sentAt) != 0 {
		t.Fatalf("send times not pruned: %v", p.sentAt)
	}
}

func TestPacerBaseIsTheShortestRecentRoundTrip(t *testing.T) {
	p := newPacer()
	if p.base() != 0 {
		t.Fatalf("base = %v before any acknowledgement", p.base())
	}
	now := time.Now()
	id := uint64(0)
	trip := func(rtt time.Duration) {
		id++
		p.onSend(id, now)
		now = now.Add(rtt)
		p.onAck(id, now)
	}
	trip(80 * time.Millisecond)
	trip(20 * time.Millisecond)
	trip(300 * time.Millisecond)
	if got := p.base(); got != 20*time.Millisecond {
		t.Fatalf("base = %v, want the shortest of 80, 20 and 300 ms", got)
	}
	// A slow frame at the start of a new period must not become the base:
	// the period before still counts.
	now = now.Add(baseRTTWindow + time.Second)
	trip(300 * time.Millisecond)
	if got := p.base(); got != 20*time.Millisecond {
		t.Fatalf("base = %v right after a period ended, want still 20 ms", got)
	}
	trip(60 * time.Millisecond)
	// Two periods on, the path is taken to have changed.
	now = now.Add(baseRTTWindow + time.Second)
	trip(70 * time.Millisecond)
	if got := p.base(); got != 60*time.Millisecond {
		t.Fatalf("base = %v, want 60 ms once the old period is forgotten", got)
	}
}
