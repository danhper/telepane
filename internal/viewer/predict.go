package viewer

import (
	"slices"
	"time"
	"unicode/utf8"

	"github.com/danhper/telepane/internal/frame"
)

// PredictMode controls speculative local echo of typed keys.
type PredictMode int

const (
	// PredictNever disables speculative local echo.
	PredictNever PredictMode = iota
	// PredictAdaptive displays predictions once the remote program has
	// confirmed echoing and either echo latency exceeds predictRTTThreshold
	// or a keystroke has waited predictShowDelay.
	PredictAdaptive
	// PredictAlways displays predictions immediately on every editable key.
	PredictAlways
)

// Speculative local echo timings. They are variables so that tests can shorten
// them; set them before calling Run.
var (
	// predictRTTThreshold is the confirmed echo latency above which adaptive
	// mode enters its sticky display window.
	predictRTTThreshold = 30 * time.Millisecond
	// predictShowDelay is how long an unconfirmed prediction waits before
	// adaptive mode displays it immediately.
	predictShowDelay = 50 * time.Millisecond
	// predictUnderlineDelay is how long an unconfirmed prediction waits before
	// it is drawn underlined to distinguish local echo from confirmed state.
	predictUnderlineDelay = 100 * time.Millisecond
	// predictShowWindow is how long adaptive mode stays in immediate-display
	// mode after observing high echo latency or a stalled prediction.
	predictShowWindow = 5 * time.Second
	// predictGraceWindow is how long a prediction may wait after a Frame with
	// Frame.InputSeq >= seq (or a covering Pong) before a missing echo counts
	// as a mismatch. The daemon stamps InputSeq when passing bytes to tmux,
	// before the remote program has necessarily read and redrawn.
	predictGraceWindow = 100 * time.Millisecond
)

// predictVerifyCount is the number of confirmed character echoes required
// before adaptive mode promotes a new epoch out of tentative (hidden) state.
const predictVerifyCount = 2

// maxPredictChunk caps the byte length of a single read eligible for local
// prediction so pastes and multi-key bursts are left to the remote program.
const maxPredictChunk = 16

type editKind int

const (
	editChar editKind = iota
	editBackspace
	editLeft
	editRight
)

type predKey struct {
	kind  editKind
	r     rune
	width int
}

type prediction struct {
	seq     uint64
	at      time.Time
	key     predKey
	ackedAt time.Time
}

// predictor tracks speculative local edits on the cursor row and verifies them
// against incoming Frames using Frame.InputSeq.
type predictor struct {
	mode      PredictMode
	epoch     uint64
	tentative uint64
	verified  int
	showUntil time.Time

	hasBase   bool
	baseCells []frame.Cell
	baseX     int
	y         int
	cols      int
	rows      int
	alt       bool

	preds []prediction
}

func newPredictor(mode PredictMode) predictor {
	return predictor{mode: mode, epoch: 1, tentative: 1}
}

// reset discards pending predictions and returns to a fresh tentative epoch.
func (p *predictor) reset() {
	p.killEpoch()
	p.hasBase = false
	p.baseCells = nil
}

// killEpoch invalidates pending predictions and requires the remote program to
// re-confirm echoing before adaptive mode displays again.
func (p *predictor) killEpoch() {
	p.preds = p.preds[:0]
	p.epoch++
	p.tentative = p.epoch
	p.verified = 0
}

func (p *predictor) setBase(s *frame.State) {
	if s == nil || !s.Cursor.Visible || s.Cols <= 0 || s.Rows <= 0 ||
		s.Cursor.Y < 0 || s.Cursor.Y >= s.Rows || s.Cursor.Y >= len(s.Lines) ||
		s.Cursor.X < 0 || s.Cursor.X > s.Cols {
		p.hasBase = false
		p.baseCells = nil
		return
	}
	p.hasBase = true
	p.y = s.Cursor.Y
	p.baseX = s.Cursor.X
	p.cols = s.Cols
	p.rows = s.Rows
	p.alt = s.Modes.Alt
	p.baseCells = frame.RowCells(s.Lines[p.y], s.Cols)
}

func (p *predictor) verifiedEpoch() bool {
	return p.epoch > p.tentative
}

func (p *predictor) shouldShow(now time.Time) bool {
	if p.mode == PredictNever || len(p.preds) == 0 || !p.hasBase {
		return false
	}
	if p.mode == PredictAlways {
		return true
	}
	if !p.verifiedEpoch() {
		return false
	}
	if now.Before(p.showUntil) {
		return true
	}
	return now.Sub(p.preds[0].at) >= predictShowDelay
}

// onInput records speculative predictions for chunk sent as Input.Seq seq.
// It returns true when the displayed screen may have changed.
func (p *predictor) onInput(seq uint64, chunk []byte, base *frame.State, now time.Time) bool {
	if p.mode == PredictNever {
		return false
	}
	wasShown := p.shouldShow(now)
	if base == nil || !base.Cursor.Visible || !p.hasBase {
		p.killEpoch()
		return wasShown
	}
	keys, ok := parsePredictEdits(chunk)
	if !ok {
		p.killEpoch()
		return wasShown
	}
	if len(keys) == 0 {
		return false
	}

	// Simulate existing predictions plus the new keys so we only accept edits
	// that fit within the row without crossing box borders.
	simCells := slices.Clone(p.baseCells)
	simX := p.baseX
	for _, pr := range p.preds {
		if !applyEdit(simCells, &simX, pr.key, false) {
			p.killEpoch()
			return wasShown
		}
	}
	for _, k := range keys {
		if !applyEdit(simCells, &simX, k, false) {
			p.killEpoch()
			return wasShown
		}
		p.preds = append(p.preds, prediction{seq: seq, at: now, key: k})
	}
	return wasShown || p.shouldShow(now)
}

// onFrame verifies covered predictions against next and updates the base row.
func (p *predictor) onFrame(next *frame.State, inputSeq uint64, full bool, now time.Time) {
	if p.mode == PredictNever {
		return
	}
	if next == nil || !next.Cursor.Visible || next.Cols <= 0 || next.Rows <= 0 ||
		next.Cursor.Y < 0 || next.Cursor.Y >= next.Rows || next.Cursor.Y >= len(next.Lines) {
		p.reset()
		return
	}

	if len(p.preds) == 0 {
		if full || !p.hasBase || next.Cols != p.cols || next.Rows != p.rows ||
			next.Modes.Alt != p.alt || next.Cursor.Y != p.y {
			p.killEpoch()
		}
		p.setBase(next)
		return
	}

	if full || !p.hasBase || next.Cols != p.cols || next.Rows != p.rows ||
		next.Modes.Alt != p.alt || next.Cursor.Y != p.y {
		p.killEpoch()
		p.setBase(next)
		return
	}

	actualCells := frame.RowCells(next.Lines[p.y], next.Cols)
	actualX := next.Cursor.X

	covered := 0
	for covered < len(p.preds) && p.preds[covered].seq <= inputSeq {
		covered++
	}
	if covered == 0 {
		// Frame predates every pending prediction (for example streaming
		// output in another row). Keep predictions if the cursor row itself is
		// still unchanged.
		if actualX == p.baseX && cellsTextEqual(p.baseCells, actualCells) {
			p.baseCells = actualCells
			return
		}
		p.killEpoch()
		p.setBase(next)
		return
	}

	// Simulate covered predictions step by step and take the longest prefix
	// whose resulting row text and cursor match the authoritative frame.
	simCells := slices.Clone(p.baseCells)
	simX := p.baseX
	bestMatch := 0
	for i := 0; i < covered; i++ {
		if !applyEdit(simCells, &simX, p.preds[i].key, false) {
			break
		}
		if simX == actualX && cellsTextEqual(simCells, actualCells) {
			bestMatch = i + 1
		}
	}

	changed := actualX != p.baseX || !cellsTextEqual(p.baseCells, actualCells)
	// When the cursor row is still identical to base and covered has further
	// edits past a self-cancelling prefix (such as 'a' + Backspace before 'b'),
	// wait in the grace window rather than prematurely consuming the prefix.
	if bestMatch > 0 && (bestMatch == covered || changed) {
		for i := 0; i < bestMatch; i++ {
			pr := p.preds[i]
			if now.Sub(pr.at) >= predictRTTThreshold {
				until := now.Add(predictShowWindow)
				if until.After(p.showUntil) {
					p.showUntil = until
				}
			}
			// Only visible character echoes on a changed row promote an epoch,
			// so an unchanged password prompt can never verify itself.
			if changed && pr.key.kind == editChar {
				p.verified++
				if p.verified >= predictVerifyCount {
					p.tentative = 0
				}
			}
		}
		if bestMatch == len(p.preds) {
			p.preds = p.preds[:0]
		} else {
			n := copy(p.preds, p.preds[bestMatch:])
			p.preds = p.preds[:n]
		}
		p.baseCells = actualCells
		p.baseX = actualX
		// Remaining covered predictions may still be in the remote program's
		// input buffer; start their grace window.
		for i := range p.preds {
			if p.preds[i].seq <= inputSeq && p.preds[i].ackedAt.IsZero() {
				p.preds[i].ackedAt = now
			}
		}
		return
	}

	// No prefix matched. If the cursor row is still unchanged, the remote
	// program may not have read the pty yet: allow predictGraceWindow before
	// treating it as a mismatch.
	if actualX == p.baseX && cellsTextEqual(p.baseCells, actualCells) {
		p.baseCells = actualCells
		for i := 0; i < covered; i++ {
			if p.preds[i].ackedAt.IsZero() {
				p.preds[i].ackedAt = now
			}
		}
		if now.Sub(p.preds[0].ackedAt) >= predictGraceWindow {
			p.killEpoch()
		}
		return
	}

	// The cursor row changed in a way incompatible with our predictions.
	p.killEpoch()
	p.setBase(next)
}

// onPong starts the grace window for predictions whose Input.Seq was already
// confirmed by a Pong, so silent programs (password prompts, no-op keys)
// expire promptly even when they emit no Frame.
func (p *predictor) onPong(confirmedSeq uint64, now time.Time) {
	if p.mode == PredictNever || confirmedSeq == 0 || len(p.preds) == 0 {
		return
	}
	for i := range p.preds {
		if p.preds[i].seq <= confirmedSeq && p.preds[i].ackedAt.IsZero() {
			p.preds[i].ackedAt = now
		}
	}
}

// onTick advances time-based transitions (grace-window expiry, adaptive reveal
// after predictShowDelay, and underline promotion). It returns true when the
// displayed screen may have changed.
func (p *predictor) onTick(now time.Time) bool {
	if p.mode == PredictNever || len(p.preds) == 0 {
		return false
	}
	if !p.preds[0].ackedAt.IsZero() && now.Sub(p.preds[0].ackedAt) >= predictGraceWindow {
		p.killEpoch()
		return true
	}
	if p.mode == PredictAdaptive && p.verifiedEpoch() && now.Sub(p.preds[0].at) >= predictShowDelay {
		until := now.Add(predictShowWindow)
		if until.After(p.showUntil) {
			p.showUntil = until
		}
		return true
	}
	if p.shouldShow(now) {
		return true
	}
	return false
}

// nextWake returns how long until the predictor next needs onTick.
func (p *predictor) nextWake(now time.Time) (time.Duration, bool) {
	if p.mode == PredictNever || len(p.preds) == 0 {
		return 0, false
	}
	var next time.Time
	consider := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if !p.preds[0].ackedAt.IsZero() {
		consider(p.preds[0].ackedAt.Add(predictGraceWindow))
	}
	if p.mode == PredictAdaptive && p.verifiedEpoch() && !now.Before(p.showUntil) {
		consider(p.preds[0].at.Add(predictShowDelay))
	}
	if p.shouldShow(now) {
		for _, pr := range p.preds {
			if pr.key.kind == editChar && now.Sub(pr.at) < predictUnderlineDelay {
				consider(pr.at.Add(predictUnderlineDelay))
				break
			}
		}
	}
	if next.IsZero() {
		return 0, false
	}
	return max(next.Sub(now), 0), true
}

// Apply returns the State to paint: base unchanged when no prediction should
// be shown, or a shallow copy with the predicted cursor row overlaid.
func (p *predictor) Apply(base *frame.State, now time.Time) *frame.State {
	if base == nil || !p.shouldShow(now) || p.y < 0 || p.y >= len(base.Lines) ||
		base.Cols != p.cols || base.Rows != p.rows {
		return base
	}
	cells := frame.RowCells(base.Lines[p.y], base.Cols)
	curX := base.Cursor.X
	for _, pr := range p.preds {
		underline := pr.key.kind == editChar && now.Sub(pr.at) >= predictUnderlineDelay
		if !applyEdit(cells, &curX, pr.key, underline) {
			return base
		}
	}
	out := *base
	out.Lines = slices.Clone(base.Lines)
	out.Lines[p.y] = frame.RenderRow(cells)
	out.Cursor.X = curX
	out.Cursor.Y = p.y
	return &out
}

// parsePredictEdits decodes a raw keystroke chunk into predictable edits. Any
// control key, escape sequence other than Left/Right arrows, invalid UTF-8, or
// burst larger than maxPredictChunk returns ok=false.
func parsePredictEdits(chunk []byte) ([]predKey, bool) {
	if len(chunk) == 0 {
		return nil, true
	}
	if len(chunk) > maxPredictChunk {
		return nil, false
	}
	var out []predKey
	for i := 0; i < len(chunk); {
		b := chunk[i]
		switch {
		case b == 0x7f || b == 0x08:
			out = append(out, predKey{kind: editBackspace})
			i++
		case b == 0x1b:
			if i+2 < len(chunk) && (chunk[i+1] == '[' || chunk[i+1] == 'O') {
				switch chunk[i+2] {
				case 'D':
					out = append(out, predKey{kind: editLeft})
					i += 3
					continue
				case 'C':
					out = append(out, predKey{kind: editRight})
					i += 3
					continue
				}
			}
			return nil, false
		case b >= 0x20 && b < 0x7f:
			out = append(out, predKey{kind: editChar, r: rune(b), width: 1})
			i++
		case b >= 0x80:
			r, sz := utf8.DecodeRune(chunk[i:])
			if r == utf8.RuneError && sz == 1 {
				return nil, false
			}
			w := frame.RuneWidth(r)
			if w == 0 {
				return nil, false
			}
			out = append(out, predKey{kind: editChar, r: r, width: w})
			i += sz
		default:
			return nil, false
		}
	}
	return out, true
}

// applyEdit mutates cells and curX in place according to k. It returns false
// when the edit would leave the row or cross a box-drawing border.
func applyEdit(cells []frame.Cell, curX *int, k predKey, underline bool) bool {
	x := *curX
	switch k.kind {
	case editChar:
		w := k.width
		if x < 0 || x+w > len(cells) {
			return false
		}
		limit := editableLimit(cells, x)
		if x+w > limit {
			return false
		}
		if limit < len(cells) {
			// Bounded by a box border: only shift right when trailing cells
			// before the border are blank so existing text is not clipped.
			for j := limit - w; j < limit; j++ {
				if !cells[j].Blank() {
					return false
				}
			}
		}
		sgr := cells[x].SGR
		if underline {
			sgr += "\x1b[4m"
		}
		if cells[x].Width == 0 && x > 0 {
			cells[x-1].Text = ""
			cells[x-1].Width = 1
			cells[x].Width = 1
		}
		if x+w < limit {
			if last := limit - w - 1; last >= x && cells[last].Width == 2 {
				cells[last].Text = ""
				cells[last].Width = 1
			}
			copy(cells[x+w:limit], cells[x:limit-w])
		} else if w == 1 && cells[x].Width == 2 && x+1 < len(cells) {
			cells[x+1].Text = ""
			cells[x+1].Width = 1
		}
		cells[x] = frame.Cell{Text: string(k.r), Width: w, SGR: sgr}
		if w == 2 {
			cells[x+1] = frame.Cell{Width: 0, SGR: sgr}
		}
		*curX = x + w
		return true

	case editBackspace:
		if x <= 0 || x > len(cells) {
			return false
		}
		w := 1
		if cells[x-1].Width == 0 && x >= 2 && cells[x-2].Width == 2 {
			w = 2
		}
		if isBorderCell(cells[x-w]) {
			return false
		}
		limit := editableLimit(cells, x)
		fillSGR := ""
		if limit > 0 {
			fillSGR = cells[limit-1].SGR
		}
		copy(cells[x-w:limit-w], cells[x:limit])
		for j := limit - w; j < limit; j++ {
			cells[j] = frame.Cell{Width: 1, SGR: fillSGR}
		}
		*curX = x - w
		return true

	case editLeft:
		if x <= 0 || x > len(cells) {
			return false
		}
		w := 1
		if cells[x-1].Width == 0 && x >= 2 && cells[x-2].Width == 2 {
			w = 2
		}
		if isBorderCell(cells[x-w]) {
			return false
		}
		*curX = x - w
		return true

	case editRight:
		if x < 0 || x >= len(cells) {
			return false
		}
		if cells[x].Blank() || isBorderCell(cells[x]) {
			return false
		}
		w := 1
		if cells[x].Width == 2 {
			w = 2
		}
		if x+w > len(cells) {
			return false
		}
		*curX = x + w
		return true
	}
	return false
}

func editableLimit(cells []frame.Cell, from int) int {
	for i := from; i < len(cells); i++ {
		if isBorderCell(cells[i]) {
			return i
		}
	}
	return len(cells)
}

// isBorderCell reports whether c holds a Unicode Box Drawing character
// (U+2500..U+257F), used by TUIs for framed input boxes.
func isBorderCell(c frame.Cell) bool {
	if c.Text == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(c.Text)
	return r >= 0x2500 && r <= 0x257f
}

func cellsTextEqual(a, b []frame.Cell) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Width != b[i].Width {
			return false
		}
		ta, tb := a[i].Text, b[i].Text
		if ta == "" {
			ta = " "
		}
		if tb == "" {
			tb = " "
		}
		if ta != tb {
			return false
		}
	}
	return true
}

func (v *viewer) armPredictTimer(now time.Time) {
	if v.predictTimer == nil {
		return
	}
	d, ok := v.predict.nextWake(now)
	if !ok {
		v.predictTimer.Stop()
		return
	}
	v.predictTimer.Reset(d)
}

func (v *viewer) flushPredictPaint() error {
	if !v.predictDirty {
		return nil
	}
	v.predictDirty = false
	now := time.Now()
	v.armPredictTimer(now)
	if v.state == nil {
		return nil
	}
	if err := v.p.Paint(v.predict.Apply(v.state, now)); err != nil {
		return err
	}
	return nil
}
