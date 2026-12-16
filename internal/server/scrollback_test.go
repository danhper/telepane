package server

import (
	"context"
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
	pad   string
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
			sb.onAck(1, *now, 0)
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
	// The viewer holds every row ever added, each once.
	if len(v.rows) != f.added {
		t.Fatalf("the viewer holds %d rows, want all %d", len(v.rows), f.added)
	}
	for i, r := range v.rows {
		if want := fmt.Sprintf("row %d", i+1); string(r) != want {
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
	if sb.onAck(6, now, 0) {
		t.Fatal("an older acknowledgement released the batch")
	}
	if !sb.onAck(7, now, 0) {
		t.Fatal("the acknowledgement did not release the batch")
	}
	if b, _ := sb.collect(context.Background(), f, "%1", f.snap(sb), now, time.Time{}, 1); len(b.lines) == 0 || b.reset {
		t.Fatalf("after the acknowledgement: %d rows, reset %v", len(b.lines), b.reset)
	}
}

// fakeLink acknowledges frames as a link of a given rate would.
type fakeLink struct {
	t    *testing.T
	sb   *scrollback
	f    *fakeHistory
	now  time.Time
	base time.Duration
	// rate is what the link carries, in bytes per second, and packed how
	// many bytes on the wire a byte of history takes.
	rate   float64
	packed float64
}

// send lets the scrollback make one frame and acknowledges it after the time
// the link needs for it, plus extra. It returns the frame's size on the wire.
func (l *fakeLink) send(extra time.Duration) int {
	l.t.Helper()
	b, err := l.sb.collect(context.Background(), l.f, "%1", l.f.snap(l.sb), l.now, time.Time{}, maxHistoryRequests)
	if err != nil || len(b.lines) == 0 {
		l.t.Fatalf("collect = %d rows, %v", len(b.lines), err)
	}
	raw := 0
	for _, r := range b.lines {
		raw += len(r)
	}
	wire := int(float64(raw) * l.packed)
	l.sb.sent(1, l.now, wire)
	l.now = l.now.Add(l.base + time.Duration(float64(wire)/l.rate*float64(time.Second)) + extra)
	l.sb.onAck(1, l.now, l.base)
	return wire
}

func newFakeLink(t *testing.T, rate float64) *fakeLink {
	f := newFakeHistory(1_000_000)
	f.pad = strings.Repeat(" word", 40)
	f.add(400_000)
	return &fakeLink{
		t: t, sb: newScrollback(100_000), f: f, now: time.Now(),
		base: 100 * time.Millisecond, rate: rate, packed: 0.2,
	}
}

func TestScrollbackFillsAFastLink(t *testing.T) {
	l := newFakeLink(t, 10e6)
	first := l.send(0)
	var wire int
	for range 6 {
		wire = l.send(0)
	}
	// All that four requests read, about 100 kB before compression.
	if want := int(float64(maxHistoryRequests*historyRowsPerRequest*200) * l.packed); wire < want {
		t.Fatalf("frames went from %d to %d bytes on a link that takes 10 MB/s, want at least %d", first, wire, want)
	}

	// Jitter and a lost packet now and then delay a frame of any size. That
	// makes the estimate careful, but must not be taken for a thin link.
	for i := range 60 {
		extra := time.Duration(10+i%5*12) * time.Millisecond
		if i%7 == 0 {
			extra = 400 * time.Millisecond
		}
		if got := l.send(extra); got < wire/2 {
			t.Fatalf("frame %d on a jittery link was %d bytes, want about the %d from before", i, got, wire)
		}
	}
}

func TestScrollbackSparesAThinLink(t *testing.T) {
	for name, jitter := range map[string]func(i int) time.Duration{
		"steady":  func(int) time.Duration { return 0 },
		"jittery": func(i int) time.Duration { return time.Duration(i%4*15) * time.Millisecond },
	} {
		t.Run(name, func(t *testing.T) {
			// 256 kbit/s: 20 ms of it are 640 bytes.
			l := newFakeLink(t, 32_000)
			most := 0
			for i := range 60 {
				wire := l.send(jitter(i))
				if i >= 2 {
					most = max(most, wire)
				}
				if wire < minHistoryWire/2 {
					t.Fatalf("frame %d was %d bytes: history must keep moving", i, wire)
				}
			}
			// The budget is in rows, so a frame goes over by up to a row.
			if limit := int(l.rate*historyTarget.Seconds()) + 300; most > limit {
				t.Fatalf("a frame took %d bytes of a link that carries %d in %v", most, limit-300, historyTarget)
			}
		})
	}
}

func TestScrollbackLearnsHowWellHistoryCompresses(t *testing.T) {
	// Text that packs twenty-fold: far more rows fit the same link.
	l := newFakeLink(t, 32_000)
	l.packed = 0.05
	var wire int
	for range 30 {
		wire = l.send(0)
	}
	if lo, hi := 400, int(l.rate*historyTarget.Seconds())+300; wire < lo || wire > hi {
		t.Fatalf("frames are %d bytes on the wire, want between %d and %d", wire, lo, hi)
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
			sb.onAck(1, now, 0)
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
	sb.onAck(1, now, 0)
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
		sb.onAck(1, now, 0)
	}
	pump(t, sb, f, v, &now)
	for i, r := range v.rows {
		if want := fmt.Sprintf("row %d", i+1); string(r) != want {
			t.Fatalf("row %d of the viewer is %q, want %q", i, r, want)
		}
	}
	if len(v.rows) != f.added {
		t.Fatalf("the viewer holds %d rows, want all %d", len(v.rows), f.added)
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
			if have, most := len(v.rows), min(len(f.rows), keep); have < most && len(v.rows) < len(f.rows) {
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
