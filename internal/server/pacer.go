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
)

// pacer decides when the next frame may be sent. It is not safe for
// concurrent use; the attach session's frame loop owns it.
type pacer struct {
	srtt     time.Duration
	haveRTT  bool
	lastSend time.Time
	lastID   uint64
	acked    uint64
	sentAt   map[uint64]time.Time
}

func newPacer() *pacer {
	return &pacer{sentAt: make(map[uint64]time.Time)}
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

// onSend records that frame id was sent at now. Ids must increase by one.
func (p *pacer) onSend(id uint64, now time.Time) {
	p.lastID = id
	p.lastSend = now
	p.sentAt[id] = now
}

// onAck records that the viewer has painted every frame up to id. Stale and
// impossible ids are ignored.
func (p *pacer) onAck(id uint64, now time.Time) {
	if id <= p.acked || id > p.lastID {
		return
	}
	if sent, ok := p.sentAt[id]; ok {
		sample := max(now.Sub(sent), 0)
		if p.haveRTT {
			p.srtt += (sample - p.srtt) / 8
		} else {
			p.srtt = sample
			p.haveRTT = true
		}
	}
	for i := p.acked + 1; i <= id; i++ {
		delete(p.sentAt, i)
	}
	p.acked = id
}
