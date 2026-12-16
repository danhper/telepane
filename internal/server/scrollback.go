package server

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
)

// Limits of scrollback sync. See docs/protocol.md, "Scrollback".
const (
	// maxScrollback is the most history rows a viewer may ask to keep.
	maxScrollback = 100_000
	// anchorRows is how many of the rows sent last are read again with every
	// request, to prove that the history did not move underneath.
	anchorRows = 4
	// historyRowsPerRequest bounds the rows read from tmux in one request,
	// which keeps a request to a few milliseconds of the tmux server's time
	// (BenchmarkHistory in tmuxctl). maxHistoryRequests bounds the requests
	// made for one frame; the session allows more than one only when frames
	// are far apart, so that the share of the tmux server's time stays small.
	historyRowsPerRequest = 128
	maxHistoryRequests    = 4
	// trimProbes is how many drops of old rows are looked for when the rows
	// sent last are no longer where they were.
	trimProbes = 10

	// A frame carries no more history than the link takes in about
	// historyTarget, so that history costs the echo of a keystroke at most
	// about that much. What the link takes is measured: a frame of w bytes
	// on the wire that was acknowledged t later than the shortest round trip
	// went through at w/t or faster. Jitter and lost packets only make t
	// longer, so the best of the last historySamples frames is the estimate.
	// It can err on the low side on a link with jitter, never on the high
	// side, and it grows by itself as larger frames are sent.
	historyTarget  = 20 * time.Millisecond
	historySamples = 8
	// The wire budget before any measurement and its bounds. The lower bound
	// keeps frames large enough to measure with.
	initHistoryWire = 600
	minHistoryWire  = 400
	maxHistoryWire  = 256 << 10
	// minSampleWire is the smallest frame taken as a measurement of the link.
	minSampleWire = 256
	// maxHistoryBytes bounds the uncompressed history in one frame.
	maxHistoryBytes = 1 << 20
	// historyTypingPause is how long after a keystroke history that does not
	// fit one frame stays back. A backlog is sent in the pauses of typing, so
	// that it never stands between a keystroke and its echo.
	historyTypingPause = 200 * time.Millisecond
)

// resyncDelay is how long the history is left alone after the pane or the
// viewer changed size, so that a window being dragged is read once at the end.
// It is a variable so that tests can shorten it; a session copies it when it
// starts.
var resyncDelay = 250 * time.Millisecond

// historySource reads rows of a pane's history. *tmuxctl.Control is one.
type historySource interface {
	History(ctx context.Context, pane string, indices []int) (*tmuxctl.HistoryRows, error)
}

// historyBatch is the history one frame carries.
type historyBatch struct {
	lines [][]byte
	// reset tells the viewer that lines do not continue what it holds.
	reset bool
}

func (b historyBatch) empty() bool { return len(b.lines) == 0 && !b.reset }

// scrollback keeps a viewer's scrollback equal to the tail of a pane's
// history. It belongs to the attach session's frame loop.
//
// tmux only says how many rows the history has. That number grows with every
// row that scrolls off, drops by a tenth of the limit when the limit is
// reached, drops to zero when the program clears the history, and changes
// arbitrarily when a resize reflows it. So the count alone cannot say which
// rows are new. The tracker remembers the index, counted from the oldest row,
// of the first row the viewer lacks, and the content of the last rows it sent.
// Before sending more it reads those rows again: if they are where it left
// them, what follows is new. If not, it looks for them where a drop of old
// rows would have put them. If they are nowhere, the viewer is told to drop
// its scrollback and is sent the tail of the history again. Losing track
// therefore costs bytes, never correctness.
type scrollback struct {
	limit int

	// synced reports that the viewer's scrollback ends just before next.
	synced bool
	// next is the index of the first row the viewer lacks.
	next int
	// anchor holds the last rows sent, oldest first: rows next-len(anchor) to
	// next-1.
	anchor [][]byte
	// cols and rows are the pane size next and anchor are valid for.
	cols, rows int
	// holdUntil delays the next read after a size change, by resync.
	holdUntil time.Time
	resync    time.Duration
	// yieldUntil is until when the backlog stays back for the viewer's
	// typing; zero when it does not.
	yieldUntil time.Time

	// carrier is the unacknowledged frame that carries history, zero when
	// there is none. Only one is in flight at a time, so that history never
	// queues ahead of more than one screen update. carrierRaw is the size of
	// its history rows and carrierWire what the frame cost on the wire.
	carrier     uint64
	carrierAt   time.Time
	carrierRaw  int
	carrierWire int
	// rates holds the rate, in bytes per second, at which each of the last
	// carrier frames went through at least.
	rates []float64
	// ratio is the bytes on the wire per byte of history rows, lately.
	ratio  float64
	avgRow int
}

func newScrollback(limit int) *scrollback {
	return &scrollback{limit: min(limit, maxScrollback), resync: resyncDelay, ratio: 0.25, avgRow: 80}
}

// invalidate makes the next batch start over: the history may have been
// reflowed, or the viewer's terminal may have rearranged its scrollback.
func (b *scrollback) invalidate(now time.Time) {
	b.synced = false
	b.anchor = nil
	b.holdUntil = now.Add(b.resync)
}

// probe is the index of the history row to read along with the next screen
// capture: the last row sent. It is -1 when there is none.
func (b *scrollback) probe() int {
	if !b.synced || len(b.anchor) == 0 {
		return -1
	}
	return b.next - 1
}

// pending reports whether the viewer lacks rows of the history snap
// describes. The size alone does not tell: a full history is back at the
// same size whenever tmux dropped old rows and as many new ones came, so the
// row read along with the capture has to be the one sent last, too.
func (b *scrollback) pending(snap *tmuxctl.Snapshot) bool {
	if !b.synced || snap.HistorySize != b.next {
		return true
	}
	if n := len(b.anchor); n > 0 && snap.ProbeIndex == b.next-1 {
		return !bytes.Equal(snap.Probe, b.anchor[n-1])
	}
	return false
}

// blocked reports that nothing can be collected at now, and why: a carrier
// frame is unacknowledged, or a size change is being waited out.
func (b *scrollback) blocked(now time.Time) bool {
	return b.carrier != 0 || now.Before(b.holdUntil)
}

// collect returns the history to send with the frame made from snap, read
// from tmux in at most requests requests. It returns only rows that had left
// the screen when snap was taken, so that the viewer's scrollback and screen
// never overlap. typed is when the viewer last typed. An empty batch means
// there is nothing to send now.
func (b *scrollback) collect(ctx context.Context, src historySource, pane string, snap *tmuxctl.Snapshot, now, typed time.Time, requests int) (historyBatch, error) {
	if snap.Cols != b.cols || snap.Rows != b.rows {
		if b.cols != 0 {
			// A new width reflows the history and a new height moves rows
			// between history and screen.
			b.invalidate(now)
		}
		b.cols, b.rows = snap.Cols, snap.Rows
	}
	if b.blocked(now) || !b.pending(snap) {
		return historyBatch{}, nil
	}
	if b.synced && snap.HistorySize-b.next > b.limit {
		// Further behind than the viewer keeps: skip to the tail.
		b.synced = false
	}
	var out historyBatch
	budget, spent := b.budget(), 0
	b.yieldUntil = time.Time{}
	if quiet := typed.Add(historyTypingPause); now.Before(quiet) &&
		(!b.synced || (snap.HistorySize-b.next)*b.avgRow > budget) {
		// More than one frame's worth while the viewer types: wait for a
		// pause. Rows that fit one frame, such as what a command just
		// printed on a fast link, go at once.
		b.yieldUntil = quiet
		return historyBatch{}, nil
	}
	for range min(max(requests, 1), maxHistoryRequests) {
		part, err := b.read(ctx, src, pane, snap, budget-spent)
		if err != nil {
			return historyBatch{}, err
		}
		if part.reset {
			// Whatever was read before belongs to a history that is gone.
			out, spent = historyBatch{reset: true}, 0
		}
		out.lines = append(out.lines, part.lines...)
		for _, l := range part.lines {
			spent += len(l)
		}
		if len(part.lines) < historyRowsPerRequest || spent >= budget || b.next >= snap.HistorySize {
			break
		}
	}
	b.carrierRaw = spent
	return out, nil
}

// budget is how many bytes of history rows the next frame may carry: what
// the link is estimated to take in historyTarget, before compression.
func (b *scrollback) budget() int {
	wire := float64(initHistoryWire)
	if len(b.rates) > 0 {
		wire = slices.Max(b.rates) * historyTarget.Seconds()
	}
	wire = min(max(wire, minHistoryWire), maxHistoryWire)
	return min(int(wire/b.ratio), maxHistoryBytes)
}

// read makes one batch of at most budget bytes, in one request when the
// rows sent last are where they were.
func (b *scrollback) read(ctx context.Context, src historySource, pane string, snap *tmuxctl.Snapshot, budget int) (historyBatch, error) {
	size := snap.HistorySize
	// One pass reads the new rows. More are needed after rows were found in a
	// new place, or were not found at all.
	for range 3 {
		if !b.synced {
			return b.restart(ctx, src, pane, snap, budget)
		}
		if size < b.next {
			if ok, err := b.relocate(ctx, src, pane, snap); err != nil {
				return historyBatch{}, err
			} else if !ok {
				b.synced = false
			}
			continue
		}
		k := len(b.anchor)
		n := b.want(size-b.next, budget)
		res, err := src.History(ctx, pane, span(b.next-k, k+n))
		if err != nil {
			return historyBatch{}, err
		}
		if stale(res, snap) {
			return historyBatch{}, nil
		}
		if rowsEqual(res.Lines[:k], b.anchor) {
			lines := res.Lines[k:]
			b.advance(lines)
			return historyBatch{lines: lines}, nil
		}
		if ok, err := b.relocate(ctx, src, pane, snap); err != nil {
			return historyBatch{}, err
		} else if !ok {
			b.synced = false
		}
	}
	return historyBatch{}, nil
}

// restart begins again from the tail of the history.
func (b *scrollback) restart(ctx context.Context, src historySource, pane string, snap *tmuxctl.Snapshot, budget int) (historyBatch, error) {
	start := max(0, snap.HistorySize-b.limit)
	n := b.want(snap.HistorySize-start, budget)
	res, err := src.History(ctx, pane, span(start, n))
	if err != nil {
		return historyBatch{}, err
	}
	if stale(res, snap) {
		return historyBatch{}, nil
	}
	b.synced = true
	b.next = start
	b.anchor = nil
	b.advance(res.Lines)
	return historyBatch{lines: res.Lines, reset: true}, nil
}

// relocate looks for the anchor rows where they would be after tmux dropped
// old rows one or more times, and moves next there. It reports false when
// they are not found: the history was cleared or rewritten.
func (b *scrollback) relocate(ctx context.Context, src historySource, pane string, snap *tmuxctl.Snapshot) (bool, error) {
	k := len(b.anchor)
	if k == 0 {
		return false, nil
	}
	// tmux drops a tenth of the limit, at least one row, when the history is
	// full (grid_collect_history).
	step := max(snap.HistoryLimit/10, 1)
	var candidates, indices []int
	for m := 1; m <= trimProbes; m++ {
		c := b.next - m*step
		if c < k {
			break
		}
		if c > snap.HistorySize {
			continue
		}
		candidates = append(candidates, c)
		indices = append(indices, span(c-k, k)...)
	}
	if len(candidates) == 0 {
		return false, nil
	}
	res, err := src.History(ctx, pane, indices)
	if err != nil {
		return false, err
	}
	if stale(res, snap) {
		return false, nil
	}
	for i, c := range candidates {
		if rowsEqual(res.Lines[i*k:(i+1)*k], b.anchor) {
			b.next = c
			return true, nil
		}
	}
	return false, nil
}

// want is how many of avail rows to read in one request, for budget bytes.
func (b *scrollback) want(avail, budget int) int {
	n := min(max(budget/max(b.avgRow, 1), 1), historyRowsPerRequest)
	return max(min(n, avail), 0)
}

// advance records that lines were handed over for sending.
func (b *scrollback) advance(lines [][]byte) {
	if len(lines) == 0 {
		return
	}
	b.next += len(lines)
	total := 0
	for _, l := range lines {
		total += len(l)
	}
	b.avgRow = (3*b.avgRow + total/len(lines) + 1) / 4
	keep := append(b.anchor, lines...)
	keep = keep[max(0, len(keep)-anchorRows):]
	b.anchor = make([][]byte, len(keep))
	for i, l := range keep {
		b.anchor[i] = slices.Clone(l)
	}
}

// sent records that frame id, wire bytes on the link, took the last batch
// away at now.
func (b *scrollback) sent(id uint64, now time.Time, wire int) {
	b.carrier = id
	b.carrierAt = now
	b.carrierWire = wire
	if b.carrierRaw > 0 {
		// The frame's own rows count as history here, which errs on the
		// careful side.
		r := float64(wire) / float64(b.carrierRaw)
		b.ratio = min(max(b.ratio+(r-b.ratio)/4, 0.01), 2)
	}
}

// onAck notes that every frame up to acked was painted. base is the shortest
// round trip seen on the connection lately. It reports whether history may be
// collected again.
func (b *scrollback) onAck(acked uint64, now time.Time, base time.Duration) bool {
	if b.carrier == 0 || acked < b.carrier {
		return false
	}
	b.carrier = 0
	if b.carrierWire < minSampleWire {
		// Too small to tell the link's rate from its round trip.
		return true
	}
	// No frame is acknowledged faster than the viewer can read and paint it.
	late := max(now.Sub(b.carrierAt)-base, time.Millisecond)
	b.rates = append(b.rates, float64(b.carrierWire)/late.Seconds())
	if len(b.rates) > historySamples {
		b.rates = b.rates[1:]
	}
	return true
}

// stale reports that the history changed in a way that makes res useless for
// the frame made from snap: rows were dropped or the pane changed size
// between the two requests. The next frame tries again.
func stale(res *tmuxctl.HistoryRows, snap *tmuxctl.Snapshot) bool {
	return res.Size < snap.HistorySize || res.Cols != snap.Cols || res.Rows != snap.Rows
}

// span returns n consecutive indices from first on.
func span(first, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = first + i
	}
	return out
}

func rowsEqual(a, b [][]byte) bool {
	return slices.EqualFunc(a, b, bytes.Equal)
}
