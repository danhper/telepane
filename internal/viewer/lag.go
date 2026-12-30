package viewer

import (
	"fmt"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// Lag indicator timings. They are variables so that tests can shorten them;
// set them before calling Run.
var (
	// lagProbeDelay is how long unconfirmed input waits for a confirming Frame
	// before sending a Ping, so a silent remote program (password prompt,
	// no-op key) is distinguished from a stalled link.
	lagProbeDelay = 200 * time.Millisecond
	// lagThreshold is how long an unconfirmed input or unanswered Ping waits
	// before the viewer shows a waiting notice.
	lagThreshold = 500 * time.Millisecond
	// lagTickInterval is how often the waiting notice refreshes its elapsed
	// time while a stall continues.
	lagTickInterval = time.Second
)

// inputBucket coalesces rapid consecutive inputs into one timestamped entry so
// a large paste does not grow lagState.inputs on every read.
const inputBucket = 25 * time.Millisecond

type sentInput struct {
	seq uint64
	at  time.Time
}

type inflightPing struct {
	t        int64
	at       time.Time
	inputSeq uint64
}

// lagState tracks unconfirmed inputs and unanswered pings for one connection.
type lagState struct {
	inputs    []sentInput
	pings     []inflightPing
	lastPingT int64
	probedSeq uint64
}

func (l *lagState) noteInput(seq uint64, now time.Time) {
	if n := len(l.inputs); n > 0 && now.Sub(l.inputs[n-1].at) < inputBucket {
		l.inputs[n-1].seq = seq
		return
	}
	l.inputs = append(l.inputs, sentInput{seq: seq, at: now})
}

func (l *lagState) confirmInput(seq uint64) {
	i := 0
	for i < len(l.inputs) && l.inputs[i].seq <= seq {
		i++
	}
	if i == 0 {
		return
	}
	if i == len(l.inputs) {
		l.inputs = l.inputs[:0]
		return
	}
	n := copy(l.inputs, l.inputs[i:])
	l.inputs = l.inputs[:n]
}

func (l *lagState) nextPingT(now time.Time) int64 {
	t := now.UnixNano()
	if t <= l.lastPingT {
		t = l.lastPingT + 1
	}
	l.lastPingT = t
	return t
}

func (l *lagState) notePing(t int64, now time.Time, inputSeq uint64) {
	l.pings = append(l.pings, inflightPing{t: t, at: now, inputSeq: inputSeq})
	if inputSeq > l.probedSeq {
		l.probedSeq = inputSeq
	}
}

func (l *lagState) confirmPing(t int64) uint64 {
	idx := -1
	for i, p := range l.pings {
		if p.t == t {
			idx = i
			break
		}
	}
	if idx < 0 {
		return 0
	}
	// TCP delivers in order, so a Pong for this Ping proves every earlier Ping
	// and every Input sent before it reached the daemon's readLoop.
	seq := l.pings[idx].inputSeq
	if seq > 0 {
		l.confirmInput(seq)
	}
	if idx+1 == len(l.pings) {
		l.pings = l.pings[:0]
		return seq
	}
	n := copy(l.pings, l.pings[idx+1:])
	l.pings = l.pings[:n]
	return seq
}

func (l *lagState) needsProbe(now time.Time) bool {
	return len(l.inputs) > 0 && l.probedSeq < l.inputs[0].seq && now.Sub(l.inputs[0].at) >= lagProbeDelay
}

func (l *lagState) oldest() (time.Time, bool) {
	var t time.Time
	if len(l.inputs) > 0 {
		t = l.inputs[0].at
	}
	if len(l.pings) > 0 && (t.IsZero() || l.pings[0].at.Before(t)) {
		t = l.pings[0].at
	}
	return t, !t.IsZero()
}

func (l *lagState) nextWake(now time.Time) (time.Duration, bool) {
	var next time.Time
	consider := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if len(l.inputs) > 0 && l.probedSeq < l.inputs[0].seq {
		consider(l.inputs[0].at.Add(lagProbeDelay))
	}
	if oldest, ok := l.oldest(); ok {
		elapsed := now.Sub(oldest)
		if elapsed < lagThreshold {
			consider(oldest.Add(lagThreshold))
		} else {
			step := lagTickInterval
			if step <= 0 {
				step = time.Second
			}
			consider(oldest.Add((elapsed/step + 1) * step))
		}
	}
	if next.IsZero() {
		return 0, false
	}
	return max(next.Sub(now), 0), true
}

func formatLagNotice(label string, elapsed time.Duration) string {
	secs := int(elapsed / time.Second)
	if secs < 1 {
		if label == "" {
			return "waiting..."
		}
		return "waiting for " + label + "..."
	}
	if label == "" {
		return fmt.Sprintf("waiting (%ds)...", secs)
	}
	return fmt.Sprintf("waiting for %s (%ds)...", label, secs)
}

func (v *viewer) sendPing(now time.Time) bool {
	s := v.sess
	if s == nil {
		return false
	}
	t := s.lag.nextPingT(now)
	seq := s.seq
	if !v.send(&wire.Ping{T: t}) {
		return false
	}
	s.lag.notePing(t, now, seq)
	if s.gotFrame {
		v.armLagTimer(now)
	}
	return true
}

func (v *viewer) armLagTimer(now time.Time) {
	if v.lagTimer == nil {
		return
	}
	s := v.sess
	if s == nil || !s.gotFrame {
		v.lagTimer.Stop()
		return
	}
	d, ok := s.lag.nextWake(now)
	if !ok {
		v.lagTimer.Stop()
		return
	}
	v.lagTimer.Reset(d)
}

// updateLag reconciles pending input and ping state with the lag notice and
// arms lagTimer for the next probe, threshold crossing, or elapsed-time tick.
func (v *viewer) updateLag(now time.Time) error {
	s := v.sess
	if s == nil || !s.gotFrame {
		if v.lagTimer != nil {
			v.lagTimer.Stop()
		}
		return v.setLagNotice("")
	}
	if s.lag.needsProbe(now) {
		if !v.sendPing(now) {
			return nil
		}
	}
	oldest, ok := s.lag.oldest()
	if !ok {
		if v.lagTimer != nil {
			v.lagTimer.Stop()
		}
		return v.setLagNotice("")
	}
	var want string
	if elapsed := now.Sub(oldest); elapsed >= lagThreshold {
		want = formatLagNotice(v.o.Label, elapsed)
	}
	v.armLagTimer(now)
	return v.setLagNotice(want)
}

func (v *viewer) setLagNotice(text string) error {
	if text == v.lagNotice {
		return nil
	}
	v.lagNotice = text
	return v.refreshNotice()
}
