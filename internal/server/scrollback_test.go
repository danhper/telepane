package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
)

// fakeHistory is a pane's history that behaves as tmux's does: rows are
// appended, the oldest tenth of the limit is dropped when the limit is
// reached, and the whole of it can be cleared.
type fakeHistory struct {
	limit int
	rows  [][]byte
	ids   []int // the number of each row among all rows ever added
	added int
	cols  int
	// pad is appended to every row, to give rows a size.
	pad string
	// text, when set, makes the row with a given number.
	text  func(n int) string
	calls int
	asked int
	// during runs at the start of every History call, as a program that
	// prints between two requests would.
	during func()
}

func newFakeHistory(limit int) *fakeHistory { return &fakeHistory{limit: limit, cols: 80} }

// add appends n rows. Unless text is set every row is unique.
func (f *fakeHistory) add(n int, text ...string) {
	for range n {
		if len(f.rows) >= f.limit {
			drop := min(max(f.limit/10, 1), len(f.rows))
			f.rows, f.ids = f.rows[drop:], f.ids[drop:]
		}
		f.added++
		row := fmt.Sprintf("row %d", f.added) + f.pad
		if f.text != nil {
			row = f.text(f.added)
		}
		if len(text) > 0 {
			row = text[0]
		}
		f.rows = append(f.rows, []byte(row))
		f.ids = append(f.ids, f.added)
	}
}

func (f *fakeHistory) clear() { f.rows, f.ids = nil, nil }

// snap is a capture taken for sb: it reads the row sb asks for along.
func (f *fakeHistory) snap(sb *scrollback) *tmuxctl.Snapshot {
	s := &tmuxctl.Snapshot{Cols: f.cols, Rows: 24, HistorySize: len(f.rows), HistoryLimit: f.limit, ProbeIndex: -1}
	if i := sb.probe(); i >= 0 && i < len(f.rows) {
		s.Probe, s.ProbeIndex = slices.Clone(f.rows[i]), i
	}
	return s
}

func (f *fakeHistory) History(_ context.Context, _ string, indices []int) (*tmuxctl.HistoryRows, error) {
	if f.during != nil {
		f.during()
	}
	f.calls++
	f.asked += len(indices)
	res := &tmuxctl.HistoryRows{Size: len(f.rows), Limit: f.limit, Cols: f.cols, Rows: 24}
	for _, i := range indices {
		if i < len(f.rows) {
			res.Lines = append(res.Lines, slices.Clone(f.rows[i]))
		} else {
			// Past the history tmux answers with rows of the screen.
			res.Lines = append(res.Lines, []byte("on screen"))
		}
	}
	return res, nil
}

// fakeViewer is the scrollback of a terminal: what the frames add up to.
type fakeViewer struct {
	rows   [][]byte
	resets int
}

func (v *fakeViewer) apply(b historyBatch) {
	if b.reset {
		v.rows = nil
		v.resets++
	}
	v.rows = append(v.rows, b.lines...)
}

// pump collects, as the frame loop does, until the viewer lacks nothing. Each
// frame is acknowledged at once.
func pump(t *testing.T, sb *scrollback, f *fakeHistory, v *fakeViewer, now *time.Time) {
	t.Helper()
	for range 10_000 {
		snap := f.snap(sb)
		b, err := sb.collect(context.Background(), f, "%1", snap, *now, time.Time{}, 1+int(now.UnixNano()%4))
		if err != nil {
			t.Fatal(err)
		}
		if len(b.lines) > snap.HistorySize {
			t.Fatalf("a batch of %d rows from a history of %d", len(b.lines), snap.HistorySize)
		}
		v.apply(b)
		if len(b.lines) > 0 {
			sb.sent(1, *now, 1000)
			sb.onAck(1, *now, reference{})
		}
		if !sb.pending(f.snap(sb)) {
			return
		}
		*now = now.Add(time.Second)
	}
	t.Fatal("the scrollback never caught up")
}

// wantTail fails unless the viewer holds exactly the newest n rows of f.
func wantTail(t *testing.T, v *fakeViewer, f *fakeHistory, n int) {
	t.Helper()
	want := f.rows[len(f.rows)-n:]
	if len(v.rows) != n {
		t.Fatalf("the viewer holds %d rows, want %d", len(v.rows), n)
	}
	for i := range want {
		if string(v.rows[i]) != string(want[i]) {
			t.Fatalf("row %d of the viewer is %q, want %q", i, v.rows[i], want[i])
		}
	}
}

func TestScrollbackSendsTheHistoryThenWhatIsAdded(t *testing.T) {
	f, v, now := newFakeHistory(2000), &fakeViewer{}, time.Now()
	f.add(300)
	sb := newScrollback(1000)
	pump(t, sb, f, v, &now)
	wantTail(t, v, f, 300)
	if v.resets != 1 {
		t.Fatalf("%d resets, want the one that starts the scrollback", v.resets)
	}

	f.add(5)
	pump(t, sb, f, v, &now)
	f.add(700)
	pump(t, sb, f, v, &now)
	wantTail(t, v, f, 1005)
	if v.resets != 1 {
		t.Fatalf("%d resets, want none while rows are only added", v.resets)
	}
}

func TestScrollbackStartsAtTheLimit(t *testing.T) {
	f, v, now := newFakeHistory(5000), &fakeViewer{}, time.Now()
	f.add(3000)
	sb := newScrollback(400)
	pump(t, sb, f, v, &now)
	wantTail(t, v, f, 400)
}

func TestScrollbackDoesNothingWhenNothingChanged(t *testing.T) {
	f, v, now := newFakeHistory(2000), &fakeViewer{}, time.Now()
	f.add(50)
	sb := newScrollback(1000)
	pump(t, sb, f, v, &now)
	calls := f.calls
	for range 5 {
		b, err := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1)
		if err != nil || !b.empty() {
			t.Fatalf("collect on an unchanged history = %+v, %v", b, err)
		}
	}
	if f.calls != calls {
		t.Fatalf("%d tmux requests for an unchanged history, want none", f.calls-calls)
	}
}

func TestScrollbackFollowsRowsThatTmuxDropped(t *testing.T) {
	// With a limit of 100, ten rows go for every ten that come.
	f, v, now := newFakeHistory(100), &fakeViewer{}, time.Now()
	f.add(100)
	sb := newScrollback(5000)
	pump(t, sb, f, v, &now)
	for range 60 {
		f.add(7)
		pump(t, sb, f, v, &now)
	}
	if v.resets != 1 {
		t.Fatalf("%d resets, want none: the rows only moved", v.resets)
	}
	// The viewer holds every row since the first one it was sent, each once.
	// The history was full when it started, so that was the first row that
	// was not about to be dropped.
	if len(v.rows) != f.added-10 {
		t.Fatalf("the viewer holds %d rows, want %d", len(v.rows), f.added-10)
	}
	for i, r := range v.rows {
		if want := fmt.Sprintf("row %d", i+11); string(r) != want {
			t.Fatalf("row %d of the viewer is %q, want %q", i, r, want)
		}
	}
}

func TestScrollbackStartsOverAfterAClear(t *testing.T) {
	f, v, now := newFakeHistory(2000), &fakeViewer{}, time.Now()
	f.add(200)
	sb := newScrollback(1000)
	pump(t, sb, f, v, &now)

	f.clear()
	pump(t, sb, f, v, &now)
	if v.resets != 2 || len(v.rows) != 0 {
		t.Fatalf("after a clear: %d resets and %d rows, want a second reset and no rows", v.resets, len(v.rows))
	}

	// Cleared and filled again past the old size, between two looks: only
	// the rows themselves can tell.
	f.add(150)
	pump(t, sb, f, v, &now)
	f.clear()
	f.add(400)
	pump(t, sb, f, v, &now)
	wantTail(t, v, f, 400)
	if v.resets != 3 {
		t.Fatalf("%d resets, want 3", v.resets)
	}
}

func TestScrollbackSkipsAheadWhenFarBehind(t *testing.T) {
	f, v, now := newFakeHistory(50_000), &fakeViewer{}, time.Now()
	f.add(100)
	sb := newScrollback(300)
	pump(t, sb, f, v, &now)
	f.add(5000)
	pump(t, sb, f, v, &now)
	wantTail(t, v, f, 300)
	if v.resets != 2 {
		t.Fatalf("%d resets, want 2: the viewer was further behind than it keeps", v.resets)
	}
}

func TestScrollbackWaitsOutAResize(t *testing.T) {
	f, v, now := newFakeHistory(2000), &fakeViewer{}, time.Now()
	f.add(100)
	sb := newScrollback(1000)
	pump(t, sb, f, v, &now)

	// A new width reflows the history: other rows, another count.
	f.cols = 60
	f.clear()
	f.add(140)
	b, err := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1)
	if err != nil || !b.empty() {
		t.Fatalf("collect right after a resize = %+v, %v; want nothing yet", b, err)
	}
	if !sb.blocked(now) || !sb.pending(f.snap(sb)) {
		t.Fatal("after a resize the scrollback must be pending and held back")
	}
	now = now.Add(sb.resync)
	pump(t, sb, f, v, &now)
	wantTail(t, v, f, 140)
	if v.resets != 2 {
		t.Fatalf("%d resets, want 2", v.resets)
	}
}

func TestScrollbackSendsOneBatchAtATime(t *testing.T) {
	f, now := newFakeHistory(5000), time.Now()
	f.add(1000)
	sb := newScrollback(1000)
	b, err := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1)
	if err != nil || len(b.lines) == 0 || !b.reset {
		t.Fatalf("first batch = %d rows, reset %v, %v", len(b.lines), b.reset, err)
	}
	if len(b.lines) > historyRowsPerRequest {
		t.Fatalf("a batch of %d rows, want at most %d", len(b.lines), historyRowsPerRequest)
	}
	sb.sent(7, now, 1000)
	if b, _ := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1); !b.empty() {
		t.Fatal("a second batch was collected while the first is unacknowledged")
	}
	if sb.onAck(6, now, reference{}) {
		t.Fatal("an older acknowledgement released the batch")
	}
	if !sb.onAck(7, now, reference{}) {
		t.Fatal("the acknowledgement did not release the batch")
	}
	if b, _ := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1); len(b.lines) == 0 || b.reset {
		t.Fatalf("after the acknowledgement: %d rows, reset %v", len(b.lines), b.reset)
	}
}

// fakeLink acknowledges frames as a link of a given rate would. Rows cost on
// the wire what they compress to on their own.
type fakeLink struct {
	t   *testing.T
	sb  *scrollback
	p   *pacer
	f   *fakeHistory
	now time.Time
	id  uint64
	// trip is the round trip of a frame of no size, and rate what the link
	// carries in bytes per second.
	trip time.Duration
	rate float64
	// bareExtra is how much longer the n-th empty frame takes.
	bareExtra func(n int) time.Duration
	bares     int
	// idle says that the viewer has not typed for a long time. Otherwise it
	// typed half a second before every frame: no longer typing, still there.
	idle bool
}

func (l *fakeLink) typed() time.Time {
	if l.idle {
		return time.Time{}
	}
	return l.now.Add(-500 * time.Millisecond)
}

// frame sends a frame of wire bytes and acknowledges it after the time the
// link needs for it, plus extra, the way the session does.
func (l *fakeLink) frame(wire int, history bool, extra time.Duration) {
	l.id++
	l.p.onSend(l.id, l.now, wire)
	if history {
		l.sb.sent(l.id, l.now, wire)
	}
	l.now = l.now.Add(l.trip + time.Duration(float64(wire)/l.rate*float64(time.Second)) + extra)
	ref := l.p.ref()
	l.p.onAck(l.id, l.now)
	l.sb.onAck(l.id, l.now, ref)
}

// send lets the scrollback make one frame with history and returns the
// frame's size on the wire. Like the session, it first sends an empty frame
// when none was acknowledged lately.
func (l *fakeLink) send(extra time.Duration) int {
	l.t.Helper()
	if l.now.Sub(l.p.lightAt) > referenceRefresh {
		var late time.Duration
		if l.bareExtra != nil {
			late = l.bareExtra(l.bares)
		}
		l.bares++
		l.frame(40, false, late)
	}
	b, err := l.sb.collect(context.Background(), l.f, "%1", l.f.snap(l.sb), l.now, l.typed(), maxHistoryRequests)
	if err != nil || len(b.lines) == 0 {
		l.t.Fatalf("collect = %d rows, %v", len(b.lines), err)
	}
	wire := l.sb.packedSize(b.lines)
	l.frame(wire, true, extra)
	return wire
}

// newFakeLink makes a link and a long history of rows that compress to about
// a third, as coloured program output does.
func newFakeLink(t *testing.T, rate float64) *fakeLink {
	f := newFakeHistory(1_000_000)
	f.text = func(n int) string {
		sum := sha256.Sum256([]byte{byte(n), byte(n >> 8), byte(n >> 16)})
		return fmt.Sprintf("\x1b[3%dmrow %d\x1b[0m %x some words that repeat on every row", n%8, n, sum[:20])
	}
	f.add(400_000)
	sb := newScrollback(100_000)
	t.Cleanup(sb.close)
	return &fakeLink{t: t, sb: sb, p: newPacer(), f: f, now: time.Now(), trip: 100 * time.Millisecond, rate: rate}
}

func TestScrollbackFillsAFastLink(t *testing.T) {
	l := newFakeLink(t, 10e6)
	// The first frame of a session carries the whole screen.
	l.frame(2500, false, 0)
	first := l.send(0)
	var wire int
	for range 10 {
		wire = l.send(0)
	}
	// All that four requests read.
	if rows := l.sb.next; wire < 10*first || rows < 5*maxHistoryRequests*historyRowsPerRequest {
		t.Fatalf("frames went from %d to %d bytes on a link that takes 10 MB/s, %d rows in all", first, wire, rows)
	}

	// Jitter and a lost packet now and then delay a frame of any size. That
	// makes the estimate careful, but must not be taken for a thin link.
	for i := range 60 {
		extra := time.Duration(10+i%5*12) * time.Millisecond
		if i%7 == 0 {
			extra = 400 * time.Millisecond
		}
		l.send(extra)
	}
	// It makes the estimate careful, never small for long.
	if got := l.send(0); got < wire/4 {
		t.Fatalf("after 60 frames on a jittery link a frame is %d bytes, want about the %d from before", got, wire)
	}
}

func TestScrollbackSparesAThinLink(t *testing.T) {
	// 256 kbit/s: 20 ms of it are 640 bytes.
	const rate = 32_000
	target := int(rate * historyTarget.Seconds())
	for name, tc := range map[string]struct {
		jitter func(i int) time.Duration
		// mean bounds the average frame once the rate has been found, in
		// units of the target. Jitter makes the estimate less exact.
		mean float64
	}{
		"steady":  {func(int) time.Duration { return 0 }, 1.5},
		"jittery": {func(i int) time.Duration { return time.Duration(i%4*15) * time.Millisecond }, 2.5},
	} {
		t.Run(name, func(t *testing.T) {
			l := newFakeLink(t, rate)
			// Empty frames are held up as much as any other, so the first
			// references are not the link's shortest round trip.
			l.bareExtra = func(n int) time.Duration { return tc.jitter(n + 2) }
			// The session starts with a frame that carries the screen and
			// the first history: nothing to measure against yet.
			l.frame(2500+l.send0(), true, tc.jitter(0))
			most, settled := 0, 0
			for i := 1; i < 100; i++ {
				wire := l.send(tc.jitter(i))
				most = max(most, wire)
				if i >= 20 {
					settled += wire
				}
				if wire < 200 {
					t.Fatalf("frame %d was %d bytes: history must keep moving", i, wire)
				}
			}
			// Finding the rate costs frames that are too large, never one
			// that is many times too large.
			if most > 5*target {
				t.Fatalf("a frame took %d bytes of a link that carries %d in %v", most, target, historyTarget)
			}
			if mean := float64(settled) / 80; mean > tc.mean*float64(target) || mean < 0.8*float64(target) {
				t.Fatalf("frames average %.0f bytes on a link that carries %d in %v", mean, target, historyTarget)
			}
		})
	}
}

// send0 collects the history of the session's first frame without sending
// it, and returns its size on the wire.
func (l *fakeLink) send0() int {
	l.t.Helper()
	b, err := l.sb.collect(context.Background(), l.f, "%1", l.f.snap(l.sb), l.now, l.typed(), 1)
	if err != nil || !b.reset {
		l.t.Fatalf("first collect = reset %v, %v", b.reset, err)
	}
	return l.sb.packedSize(b.lines)
}

func TestScrollbackUsesMoreOfAnIdleLink(t *testing.T) {
	const rate = 32_000
	mean := func(idle bool) float64 {
		l := newFakeLink(t, rate)
		l.idle = idle
		l.frame(2500+l.send0(), true, 0)
		total := 0
		for i := 1; i < 60; i++ {
			if wire := l.send(0); i >= 20 {
				total += wire
			}
		}
		return float64(total) / 40
	}
	active, idle := mean(false), mean(true)
	if lo, hi := 2.5*active, 3.6*active; idle < lo || idle > hi {
		t.Fatalf("frames average %.0f bytes when the viewer is idle and %.0f when it is not, want about three times as much", idle, active)
	}
	if most := rate * historyIdleTarget.Seconds() * 1.5; idle > most {
		t.Fatalf("frames average %.0f bytes on an idle link that carries %.0f in %v", idle, rate*historyIdleTarget.Seconds(), historyIdleTarget)
	}
}

func TestScrollbackIsNotFooledByItsOwnFrames(t *testing.T) {
	// Only frames with history ever cross this link, each about as large as
	// the last. Measured against one another they would all look free.
	const rate = 32_000
	l := newFakeLink(t, rate)
	l.frame(2500+l.send0(), true, 0)
	most := 0
	for range 40 {
		most = max(most, l.send(0))
	}
	if target := int(rate * historyTarget.Seconds()); most > 5*target {
		t.Fatalf("a frame took %d bytes of a link that carries %d in %v", most, target, historyTarget)
	}
}

func TestScrollbackMeasuresWhatRowsCostBeforeSendingThem(t *testing.T) {
	const rate = 32_000
	l := newFakeLink(t, rate)
	// A long run of rows that are all alike packs a hundredfold.
	l.f.rows, l.f.ids = nil, nil
	l.f.text = func(int) string { return strings.Repeat("=", 120) }
	l.f.add(30_000)
	l.frame(2500+l.send0(), true, 0)
	for range 40 {
		l.send(0)
	}
	if l.sb.ratio > 0.05 {
		t.Fatalf("ratio = %.3f after rows that pack a hundredfold", l.sb.ratio)
	}
	// Then rows that hardly pack at all: the very next frame must not take
	// the number of rows the old ones allowed.
	l.f.text = func(n int) string {
		var sb strings.Builder
		for i := range 4 {
			sum := sha256.Sum256([]byte{byte(n), byte(n >> 8), byte(n >> 16), byte(i)})
			fmt.Fprintf(&sb, "%x", sum)
		}
		return sb.String()
	}
	l.f.add(20_000)
	// Read up to where the new rows begin.
	for l.sb.next < 30_000 {
		l.send(0)
	}
	target := int(rate * historyTarget.Seconds())
	for i := range 10 {
		if wire := l.send(0); wire > 5*target {
			t.Fatalf("frame %d of rows that do not pack took %d bytes of a link that carries %d in %v", i, wire, target, historyTarget)
		}
	}
}

func TestScrollbackStartsPastTheRowsTmuxDropsNext(t *testing.T) {
	// A full history: the first tenth goes with the next row that arrives.
	f, v, now := newFakeHistory(2000), &fakeViewer{}, time.Now()
	f.add(2000)
	sb := newScrollback(10_000)
	b, err := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1)
	if err != nil || !b.reset || len(b.lines) == 0 {
		t.Fatalf("collect = %d rows, reset %v, %v", len(b.lines), b.reset, err)
	}
	if got := string(b.lines[0]); got != "row 201" {
		t.Fatalf("the first row sent is %q, want row 201: the 200 before it are about to be dropped", got)
	}
	v.apply(b)
	sb.sent(1, now, 1000)
	sb.onAck(1, now, reference{})
	// Rows arrive while the viewer catches up; tmux drops the first tenth.
	f.add(150)
	pump(t, sb, f, v, &now)
	if v.resets != 1 {
		t.Fatalf("%d resets, want 1: the place must survive the drop", v.resets)
	}
	wantTail(t, v, f, 1950)

	// A history that is not full is sent from its first row.
	f2 := newFakeHistory(2000)
	f2.add(500)
	sb2 := newScrollback(10_000)
	b, err = sb2.collect(context.Background(), f2, "%1", f2.snap(sb2), now, time.Time{}, 1)
	if err != nil || len(b.lines) == 0 || string(b.lines[0]) != "row 1" {
		t.Fatalf("a history of 500 rows starts with %q, %v", b.lines, err)
	}
}

func TestScrollbackDoesNotStartOverAllTheTime(t *testing.T) {
	// A program that prints faster than history can be sent, into a full
	// history: every time, the rows sent last are gone before the next ones.
	f, now := newFakeHistory(100), time.Now()
	f.add(100)
	sb := newScrollback(5000)
	resets := 0
	start := now
	for now.Sub(start) < 5*time.Second {
		b, err := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if b.reset {
			resets++
		}
		if len(b.lines) > 0 {
			sb.sent(1, now, 1000)
			sb.onAck(1, now, reference{})
		}
		f.add(300)
		now = now.Add(20 * time.Millisecond)
	}
	if resets < 3 || resets > 6 {
		t.Fatalf("%d resets in 5 s of output that cannot be followed, want about one a second", resets)
	}
}

func TestScrollbackWaitsForAPauseInTyping(t *testing.T) {
	f, v, now := newFakeHistory(50_000), &fakeViewer{}, time.Now()
	f.add(5000)
	sb := newScrollback(5000)
	collect := func(typed time.Time) historyBatch {
		t.Helper()
		b, err := sb.collect(context.Background(), f, "%1", f.snap(sb), now, typed, 1)
		if err != nil {
			t.Fatal(err)
		}
		v.apply(b)
		if len(b.lines) > 0 {
			sb.sent(1, now, 1000)
			sb.onAck(1, now, reference{})
		}
		return b
	}
	// A history to fetch, and a viewer that typed a moment ago.
	typed := now.Add(-50 * time.Millisecond)
	if b := collect(typed); !b.empty() {
		t.Fatalf("%d rows of a backlog were sent 50 ms after a keystroke", len(b.lines))
	}
	if want := typed.Add(historyTypingPause); !sb.yieldUntil.Equal(want) {
		t.Fatalf("the backlog waits until %v, want %v", sb.yieldUntil, want)
	}
	now = typed.Add(historyTypingPause)
	if b := collect(typed); len(b.lines) == 0 || !b.reset {
		t.Fatalf("after the pause: %d rows, reset %v", len(b.lines), b.reset)
	}
	for sb.pending(f.snap(sb)) {
		collect(typed)
	}

	// A few new rows fit one frame: they do not wait for anything.
	f.add(3)
	if b := collect(now); len(b.lines) != 3 {
		t.Fatalf("%d rows sent while typing, want the 3 new ones", len(b.lines))
	}
	// A screenful and more does, on a link that is not known to be fast.
	sb.probeWire = initHistoryWire
	f.add(2000)
	typed = now
	if b := collect(typed); !b.empty() {
		t.Fatalf("%d rows of a new backlog were sent while typing", len(b.lines))
	}
	if len(v.rows) != 5003 {
		t.Fatalf("the viewer holds %d rows, want the 5003 from before", len(v.rows))
	}
	now = typed.Add(historyTypingPause)
	for sb.pending(f.snap(sb)) {
		collect(typed)
	}
	wantTail(t, v, f, 7003)
}

func TestScrollbackTakesMoreRequestsWhenAllowed(t *testing.T) {
	f, now := newFakeHistory(50_000), time.Now()
	f.add(5000)
	sb := newScrollback(5000)
	sb.rates = []float64{1e9}
	b, err := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 3)
	if err != nil || !b.reset {
		t.Fatalf("collect = reset %v, %v", b.reset, err)
	}
	if len(b.lines) != 3*historyRowsPerRequest || f.calls != 3 {
		t.Fatalf("%d rows in %d requests, want %d rows in 3", len(b.lines), f.calls, 3*historyRowsPerRequest)
	}
	for i, r := range b.lines {
		if want := fmt.Sprintf("row %d", i+1); string(r) != want {
			t.Fatalf("row %d = %q, want %q", i, r, want)
		}
	}
	// Never more than the limit, whatever the caller allows.
	sb.sent(1, now, 1000)
	sb.onAck(1, now, reference{})
	f.calls = 0
	b, err = sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 50)
	if err != nil || len(b.lines) != maxHistoryRequests*historyRowsPerRequest || f.calls != maxHistoryRequests {
		t.Fatalf("%d rows in %d requests, %v; want %d in %d", len(b.lines), f.calls, err,
			maxHistoryRequests*historyRowsPerRequest, maxHistoryRequests)
	}
}

func TestScrollbackIgnoresAHistoryThatChangesWhileItIsRead(t *testing.T) {
	f, v, now := newFakeHistory(100), &fakeViewer{}, time.Now()
	f.add(95)
	sb := newScrollback(5000)
	pump(t, sb, f, v, &now)

	// Rows are dropped between the capture of the screen and the request for
	// the history: nothing may be sent for that screen.
	f.add(3)
	snap := f.snap(sb)
	f.during = func() { f.during = nil; f.add(4) }
	b, err := sb.collect(context.Background(), f, "%1", snap, now, time.Time{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	v.apply(b)
	if len(b.lines) > 0 {
		sb.sent(1, now, 1000)
		sb.onAck(1, now, reference{})
	}
	pump(t, sb, f, v, &now)
	// The history was nearly full at the start, so the viewer was sent it
	// from row 11 on.
	for i, r := range v.rows {
		if want := fmt.Sprintf("row %d", i+11); string(r) != want {
			t.Fatalf("row %d of the viewer is %q, want %q", i, r, want)
		}
	}
	if len(v.rows) != f.added-10 {
		t.Fatalf("the viewer holds %d rows, want %d", len(v.rows), f.added-10)
	}
}

// TestScrollbackRandom drives a history through random growth, drops and
// clears and checks, every time the viewer has caught up, that what it holds
// is what a terminal attached all along would hold: consecutive rows that end
// with the newest one.
func TestScrollbackRandom(t *testing.T) {
	for seed := range uint64(30) {
		rng := rand.New(rand.NewPCG(seed, 99))
		limit := []int{30, 100, 2000}[rng.IntN(3)]
		keep := []int{50, 500, 5000}[rng.IntN(3)]
		f, v, now := newFakeHistory(limit), &fakeViewer{}, time.Now()
		sb := newScrollback(keep)
		ids := map[string]int{}
		for step := range 300 {
			switch r := rng.IntN(100); {
			case r < 3:
				f.clear()
			case r < 6:
				f.cols = 60 + rng.IntN(60)
				f.clear()
				f.add(rng.IntN(200))
			case r < 20:
				f.add(rng.IntN(3 * limit))
			default:
				f.add(rng.IntN(12))
			}
			if rng.IntN(4) > 0 {
				// Sometimes more is printed while the history is read.
				if rng.IntN(5) == 0 {
					f.during = func() { f.during = nil; f.add(rng.IntN(8)) }
				}
				now = now.Add(time.Second)
				pump(t, sb, f, v, &now)
				f.during = nil
			} else {
				continue
			}
			for i, r := range f.rows {
				ids[string(r)] = f.ids[i]
			}
			if len(f.rows) == 0 {
				continue
			}
			if len(v.rows) == 0 {
				t.Fatalf("seed %d step %d: the viewer holds nothing of a history of %d rows", seed, step, len(f.rows))
			}
			if got, want := string(v.rows[len(v.rows)-1]), string(f.rows[len(f.rows)-1]); got != want {
				t.Fatalf("seed %d step %d: the viewer ends with %q, the history with %q", seed, step, got, want)
			}
			for i := 1; i < len(v.rows); i++ {
				a, b := ids[string(v.rows[i-1])], ids[string(v.rows[i])]
				if b != a+1 {
					t.Fatalf("seed %d step %d: %q follows %q in the viewer", seed, step, v.rows[i], v.rows[i-1])
				}
			}
			// All the viewer keeps, but for the rows of a full history that
			// tmux was about to drop when the viewer was sent it.
			if have, most := len(v.rows), min(len(f.rows), keep)-max(limit/10, 1); have < most {
				t.Fatalf("seed %d step %d: the viewer holds %d rows of %d, want at least %d", seed, step, have, len(f.rows), most)
			}
		}
	}
}

// TestScrollbackRepeatedRows checks that rows that all look the same, where
// reading them again proves nothing, do no harm.
func TestScrollbackRepeatedRows(t *testing.T) {
	f, v, now := newFakeHistory(100), &fakeViewer{}, time.Now()
	sb := newScrollback(1000)
	for range 80 {
		f.add(9, "")
		pump(t, sb, f, v, &now)
	}
	for _, r := range v.rows {
		if len(r) != 0 {
			t.Fatalf("unexpected row %q", r)
		}
	}
	if len(v.rows) < len(f.rows) {
		t.Fatalf("the viewer holds %d blank rows, the history %d", len(v.rows), len(f.rows))
	}
}
