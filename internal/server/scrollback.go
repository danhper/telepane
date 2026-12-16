package server

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/danhper/telepane/internal/tmuxctl"
)

// Limits of scrollback sync. See docs/protocol.md, "Scrollback".
const (
	// maxScrollback is the most history rows a viewer may ask to keep.
	maxScrollback = 100_000
	// anchorRows is how many of the rows sent last are read again with every
	// request, to prove that the history did not move underneath.
	anchorRows = 8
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
	// restartSpacing is the least time between two resets of the viewer's
	// scrollback that the history itself caused. A program that prints
	// faster than the link carries history, into a full history, moves the
	// rows away before they can be sent: the viewer then gets the tail anew
	// once per restartSpacing instead of all the time.
	restartSpacing = time.Second

	// A frame carries no more history than the link takes in about
	// historyTarget, so that history costs the echo of a keystroke at most
	// about that much. What the link takes is measured against the frame
	// that went through fastest lately, the reference: a frame that is w
	// bytes larger on the wire and was acknowledged t later went through at
	// w/t or faster. Jitter and lost packets only make t longer, so the best
	// of the last historySamples such frames is the estimate; it errs on the
	// low side on a bad link. While only history crosses the link the
	// session sends an empty frame now and then, so that the reference is a
	// frame of next to no size.
	//
	// A t below historyFloor is no measurement: the frame was not held up in
	// a way that can be told from the round trip, so the link may take more,
	// and the next frame may carry twice the history. A reference that was
	// itself held up makes frames look faster than they were; when
	// historyDisproof frames in a row then take more than twice
	// historyTarget and half the estimated rate, the estimates they
	// disprove are dropped.
	//
	// The echo of a keystroke is what the target protects, and a backlog is
	// not sent while the viewer types at all (historyTypingPause). So once
	// the viewer has not typed for historyIdleAfter, a frame may take
	// historyIdleTarget of the link: the first keystroke after that waits for
	// one such frame at most, and the history arrives three times as fast.
	historyTarget     = 20 * time.Millisecond
	historyIdleTarget = 60 * time.Millisecond
	historyIdleAfter  = 2 * time.Second
	historyFloor      = 5 * time.Millisecond
	historySamples    = 8
	historyDisproof   = 3
	// historyPatience is how many frames too close in size to the reference
	// to compare are sent before a larger one is tried.
	historyPatience = 4
	// The wire budget before any measurement, which is also the least it
	// ever is, and its upper bound.
	initHistoryWire = 600
	maxHistoryWire  = 256 << 10
	// minSampleWire is how much larger than the reference a frame must be to
	// count as a measurement of the link.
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
// therefore costs bytes, not correctness, with one exception: rows that all
// look the same prove nothing when they are read again, so a run of identical
// rows can hide that rows moved.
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
	// holdUntil delays the next read: after a size change, by resync, and
	// after a restart that follows another too soon.
	holdUntil time.Time
	resync    time.Duration
	// restarted is when the viewer's scrollback was last started over.
	restarted time.Time
	// yieldUntil is until when the backlog stays back for the viewer's
	// typing; zero when it does not.
	yieldUntil time.Time

	// carrier is the unacknowledged frame that carries history, zero when
	// there is none. Only one is in flight at a time, so that history never
	// queues ahead of more than one screen update. carrierWire is what the
	// frame cost on the wire, carrierBudget the wire budget its history was
	// cut to, and carrierFull says that the budget, not the backlog, decided
	// how much history it took.
	carrier       uint64
	carrierAt     time.Time
	carrierWire   int
	carrierBudget int
	carrierFull   bool
	// rates holds the rate, in bytes per second, at which each of the last
	// measured carrier frames went through at least.
	rates []float64
	// probeWire is the wire budget used while rates says less: twice the
	// budget of a frame that showed no delay. unmeasured counts the frames
	// since the last measurement that could not be compared at all, and
	// slow the frames in a row that were clearly held up.
	probeWire  int
	unmeasured int
	slow       int
	// ratio is the compressed size of a byte of history rows, lately, and
	// avgRow the size of a row. They say how many rows to read for a budget.
	ratio  float64
	avgRow int
	// packer compresses a batch on its own to see what it will cost on the
	// wire, before it is sent.
	packer *zstd.Encoder
}

func newScrollback(limit int) *scrollback {
	b := &scrollback{
		limit: min(limit, maxScrollback), resync: resyncDelay,
		probeWire: initHistoryWire, ratio: 0.25, avgRow: 80,
	}
	// Without the stream's memory of earlier frames a batch compresses a
	// little worse than it will, which errs on the careful side.
	b.packer, _ = zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(64<<10),
		zstd.WithLowerEncoderMem(true),
	)
	return b
}

// close releases what the tracker holds.
func (b *scrollback) close() {
	if b.packer != nil {
		_ = b.packer.Close()
	}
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

// blocked reports that nothing can be collected at now: a carrier frame is
// unacknowledged, or a size change or a restart is being waited out.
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
	target := historyTarget
	if now.Sub(typed) >= historyIdleAfter {
		target = historyIdleTarget
	}
	wire := b.wireBudget(target)
	budget := min(int(float64(wire)/b.ratio), maxHistoryBytes)
	b.yieldUntil = time.Time{}
	if quiet := typed.Add(historyTypingPause); now.Before(quiet) &&
		(!b.synced || (snap.HistorySize-b.next)*b.avgRow > budget) {
		// More than one frame's worth while the viewer types: wait for a
		// pause. Rows that fit one frame, such as what a command just
		// printed on a fast link, go at once.
		b.yieldUntil = quiet
		return historyBatch{}, nil
	}

	var out historyBatch
	// before holds the rows that precede out.lines, for the anchor.
	before := b.anchor
	spent := 0
	for range min(max(requests, 1), maxHistoryRequests) {
		part, err := b.read(ctx, src, pane, snap, now, budget-spent)
		if err != nil {
			return historyBatch{}, err
		}
		if part.reset {
			// Whatever was read before belongs to a history that is gone.
			out, before, spent = historyBatch{reset: true}, nil, 0
		}
		out.lines = append(out.lines, part.lines...)
		for _, l := range part.lines {
			spent += len(l)
		}
		if len(part.lines) < historyRowsPerRequest || spent >= budget || b.next >= snap.HistorySize {
			break
		}
	}
	if len(out.lines) == 0 {
		return out, nil
	}
	// How well these rows compress was a guess. Now that they are here,
	// measure it, and keep only as many as the link is to take.
	packed := b.packedSize(out.lines)
	b.ratio = min(max(b.ratio+(float64(packed)/float64(max(spent, 1))-b.ratio)/4, 0.02), 1)
	if keep := len(out.lines) * wire / max(packed, 1); packed > wire && keep < len(out.lines) {
		keep = max(keep, 1)
		b.next -= len(out.lines) - keep
		out.lines = out.lines[:keep]
		b.anchor = tail(before, out.lines)
	}
	b.carrierBudget = wire
	b.carrierFull = b.next < snap.HistorySize
	return out, nil
}

// wireBudget is how many bytes on the wire the history of the next frame may
// take: what the link is estimated to carry in target.
func (b *scrollback) wireBudget(target time.Duration) int {
	wire := float64(b.probeWire)
	if len(b.rates) > 0 {
		wire = max(wire, slices.Max(b.rates)*target.Seconds())
	}
	return int(min(wire, maxHistoryWire))
}

// packedSize is the size of rows compressed on their own.
func (b *scrollback) packedSize(rows [][]byte) int {
	if b.packer == nil {
		n := 0
		for _, r := range rows {
			n += len(r) + 1
		}
		return n
	}
	return len(b.packer.EncodeAll(bytes.Join(rows, []byte{'\n'}), nil))
}

// read makes one batch of at most budget bytes, in one request when the
// rows sent last are where they were.
func (b *scrollback) read(ctx context.Context, src historySource, pane string, snap *tmuxctl.Snapshot, now time.Time, budget int) (historyBatch, error) {
	size := snap.HistorySize
	// One pass reads the new rows. More are needed after rows were found in a
	// new place, or were not found at all.
	for range 3 {
		if !b.synced {
			return b.restart(ctx, src, pane, snap, now, budget)
		}
		if size >= b.next {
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
		}
		switch found, err := b.relocate(ctx, src, pane, snap); {
		case err != nil:
			return historyBatch{}, err
		case found == relocateLater:
			return historyBatch{}, nil
		case found == relocateLost:
			b.synced = false
		}
	}
	return historyBatch{}, nil
}

// restart begins again from the tail of the history.
func (b *scrollback) restart(ctx context.Context, src historySource, pane string, snap *tmuxctl.Snapshot, now time.Time, budget int) (historyBatch, error) {
	if !b.restarted.IsZero() && now.Sub(b.restarted) < restartSpacing {
		b.holdUntil = b.restarted.Add(restartSpacing)
		return historyBatch{}, nil
	}
	size := snap.HistorySize
	start := max(0, size-b.limit)
	// The oldest rows of a full history are the next ones tmux drops. Sending
	// them first would lose the place as soon as it does.
	if step := max(snap.HistoryLimit/10, 1); snap.HistoryLimit > 0 && size+step >= snap.HistoryLimit {
		start = max(start, min(step, size))
	}
	n := b.want(size-start, budget)
	res, err := src.History(ctx, pane, span(start, n))
	if err != nil {
		return historyBatch{}, err
	}
	if stale(res, snap) {
		return historyBatch{}, nil
	}
	b.synced = true
	b.restarted = now
	b.next = start
	b.anchor = nil
	b.advance(res.Lines)
	return historyBatch{lines: res.Lines, reset: true}, nil
}

// Outcomes of relocate.
const (
	relocateFound = iota
	// relocateLost: the rows are not where a drop of old rows would have put
	// them, so the history was cleared or rewritten.
	relocateLost
	// relocateLater: the history changed while it was read.
	relocateLater
)

// relocate looks for the anchor rows where they would be after tmux dropped
// old rows one or more times, and moves next there.
func (b *scrollback) relocate(ctx context.Context, src historySource, pane string, snap *tmuxctl.Snapshot) (int, error) {
	k := len(b.anchor)
	if k == 0 {
		return relocateLost, nil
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
		return relocateLost, nil
	}
	res, err := src.History(ctx, pane, indices)
	if err != nil {
		return relocateLost, err
	}
	if stale(res, snap) {
		return relocateLater, nil
	}
	for i, c := range candidates {
		if rowsEqual(res.Lines[i*k:(i+1)*k], b.anchor) {
			b.next = c
			return relocateFound, nil
		}
	}
	return relocateLost, nil
}

// want is how many of avail rows to read in one request, for budget bytes.
func (b *scrollback) want(avail, budget int) int {
	n := min(max(budget/max(b.avgRow, 1), 1), historyRowsPerRequest)
	return max(min(n, avail), 0)
}

// advance records that lines were read for sending.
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
	b.anchor = tail(b.anchor, lines)
}

// tail returns copies of the last anchorRows rows of before followed by rows.
func tail(before, rows [][]byte) [][]byte {
	all := append(slices.Clone(before), rows...)
	all = all[max(0, len(all)-anchorRows):]
	out := make([][]byte, len(all))
	for i, r := range all {
		out[i] = slices.Clone(r)
	}
	return out
}

// sent records that frame id, wire bytes on the link, took the last batch
// away at now.
func (b *scrollback) sent(id uint64, now time.Time, wire int) {
	b.carrier = id
	b.carrierAt = now
	b.carrierWire = wire
}

// onAck notes that every frame up to acked was painted. ref is the frame that
// went through fastest lately, as it was before this acknowledgement: a frame
// measured against itself would always look free. It reports whether history
// may be collected again.
func (b *scrollback) onAck(acked uint64, now time.Time, ref reference) bool {
	if b.carrier == 0 || acked < b.carrier {
		return false
	}
	b.carrier = 0
	comparable := ref.ok && b.carrierWire >= ref.wire+minSampleWire
	if late := now.Sub(b.carrierAt) - ref.rtt; comparable && late >= historyFloor {
		rate := float64(b.carrierWire-ref.wire) / late.Seconds()
		if late > 2*historyTarget && len(b.rates) > 0 && rate < slices.Max(b.rates)/2 {
			b.slow++
		} else {
			b.slow = 0
		}
		b.rates = append(b.rates, rate)
		if len(b.rates) > historySamples {
			b.rates = b.rates[1:]
		}
		if b.slow >= historyDisproof {
			// The link has not carried what the estimate says for several
			// frames in a row: keep only what these frames showed.
			b.rates = slices.Clone(b.rates[len(b.rates)-historyDisproof:])
			b.slow = 0
		}
		b.probeWire, b.unmeasured = initHistoryWire, 0
		return true
	}
	b.slow = 0
	if !b.carrierFull {
		// The backlog, not the budget, bounded this frame: that it went
		// through says nothing about a larger one.
		return true
	}
	b.unmeasured++
	if comparable || b.unmeasured >= historyPatience {
		b.probeWire = min(2*b.carrierBudget, maxHistoryWire)
		b.unmeasured = 0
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
