// Package server is the daemon side of telepane: the listener, attach
// sessions and RPC.
package server

import "time"

// Pacing limits. See docs/protocol.md, "Pacing".
const (
	// minFrameInterval caps the frame rate at 125 per second. A capture
	// occupies the tmux server's single thread for 0.6 ms (100x30 pane) to
	// 1.8 ms (250x70) on a 2024 desktop (BenchmarkCapture in tmuxctl), so
	// this also bounds what one viewer can cost every pane on the host.
	minFrameInterval = 8 * time.Millisecond
	maxFrameInterval = 100 * time.Millisecond
	// maxInflight is how many frames may be unacknowledged before the server
	// stops sending. It is what keeps a slow link from building a backlog: the
	// server waits, then sends the state as it is by then.
	maxInflight = 4
	// lightWire is the largest frame that counts as carrying nothing: its
	// round trip is the link's own, whatever the link's rate. An empty frame
	// is about 40 bytes.
	lightWire = 128
	// refWindow is the period over which the fastest frame is kept as the
	// reference. It is forgotten after two periods, so that a path that got
	// slower is noticed.
	refWindow = 30 * time.Second
)

// pacer decides when the next frame may be sent. It is not safe for
// concurrent use; the attach session's frame loop owns it.
type pacer struct {
	srtt    time.Duration
	haveRTT bool
	// refNow and refPrev are the fastest frames of the current and the
	// previous period of refWindow. See ref.
	refNow, refPrev reference
	refAt           time.Time
	// lightAt is when a frame of at most lightWire bytes was last
	// acknowledged: a frame whose round trip is the link's own.
	lightAt  time.Time
	lastSend time.Time
	lastID   uint64
	acked    uint64
	sent     map[uint64]sentFrame
}

// sentFrame is what the pacer remembers of an unacknowledged frame.
type sentFrame struct {
	at   time.Time
	wire int
}

// reference is the frame that went through fastest lately: its round trip and
// its size on the wire. A frame that takes longer does so because it is
// larger, or because it was held up.
type reference struct {
	rtt  time.Duration
	wire int
	ok   bool
}

func newPacer() *pacer {
	return &pacer{sent: make(map[uint64]sentFrame)}
}

// ref is the fastest frame of the last one to two periods of refWindow.
// Scrollback pacing measures the link against it. It is not ok before the
// first acknowledgement.
func (p *pacer) ref() reference {
	if p.refPrev.ok && (!p.refNow.ok || p.refPrev.rtt < p.refNow.rtt) {
		return p.refPrev
	}
	return p.refNow
}

// interval is the minimum time between two frames: half the smoothed round
// trip, within the limits.
func (p *pacer) interval() time.Duration {
	return min(max(p.srtt/2, minFrameInterval), maxFrameInterval)
}

// inflight is the number of frames sent and not yet acknowledged.
func (p *pacer) inflight() int {
	return int(p.lastID - p.acked)
}

// ready reports whether a frame may be sent at now. When it may not, wait is
// how long until the interval allows it, or zero when the pacer is waiting for
// an acknowledgement, in which case only onAck can make it ready.
func (p *pacer) ready(now time.Time) (ok bool, wait time.Duration) {
	if p.inflight() >= maxInflight {
		return false, 0
	}
	if p.lastSend.IsZero() {
		return true, 0
	}
	if elapsed := now.Sub(p.lastSend); elapsed < p.interval() {
		return false, p.interval() - elapsed
	}
	return true, 0
}

// onSend records that frame id, wire bytes on the link, was sent at now. Ids
// must increase by one.
func (p *pacer) onSend(id uint64, now time.Time, wire int) {
	p.lastID = id
	p.lastSend = now
	p.sent[id] = sentFrame{at: now, wire: wire}
}

// onAck records that the viewer has painted every frame up to id. Stale and
// impossible ids are ignored.
func (p *pacer) onAck(id uint64, now time.Time) {
	if id <= p.acked || id > p.lastID {
		return
	}
	if f, ok := p.sent[id]; ok {
		sample := max(now.Sub(f.at), 0)
		if now.Sub(p.refAt) > refWindow {
			p.refPrev, p.refNow, p.refAt = p.refNow, reference{}, now
		}
		if !p.refNow.ok || sample < p.refNow.rtt {
			p.refNow = reference{rtt: sample, wire: f.wire, ok: true}
		}
		if f.wire <= lightWire {
			p.lightAt = now
		}
		if p.haveRTT {
			p.srtt += (sample - p.srtt) / 8
		} else {
			p.srtt = sample
			p.haveRTT = true
		}
	}
	for i := p.acked + 1; i <= id; i++ {
		delete(p.sent, i)
	}
	p.acked = id
}
