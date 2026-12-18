package frame

import (
	"bytes"
	"io"
	"strconv"
)

const (
	syncOn   = "\x1b[?2026h"
	syncOff  = "\x1b[?2026l"
	resetSGR = "\x1b[0m"
	// closeLink ends an open OSC 8 hyperlink.
	closeLink = "\x1b]8;;\x1b\\"
	altOn     = "\x1b[?1049h"
	altOff    = "\x1b[?1049l"
	// wrapOff disables autowrap, so that a row that fills the terminal's
	// width does not move the cursor to the next row.
	wrapOff = "\x1b[?7l"
	// clearScrollback is ED 3.
	clearScrollback = "\x1b[3J"
	// titlePush and titlePop save and restore the terminal's window title on
	// terminals that implement the XTWINOPS title stack.
	titlePush = "\x1b[22;2t"
	titlePop  = "\x1b[23;2t"
)

// Painter draws States onto a terminal by writing escape sequences to w. It
// remembers what it painted and writes only what changed. It is not safe for
// concurrent use.
type Painter struct {
	w          io.Writer
	cols, rows int
	buf        []byte

	started bool
	// alt is the screen the terminal shows and wantAlt the one the next Paint
	// switches to. The alternate screen has no scrollback; the main screen
	// does, and rows enter it only through Scrollback.
	alt, wantAlt bool
	// mainTaken reports that the main screen has been cleared for painting.
	mainTaken bool
	// clearSaves reports that the terminal moves the rows in use to its
	// scrollback when the screen is erased (see ClearSaves).
	clearSaves bool
	// hist and histClear are scrollback changes waiting for the next Paint.
	hist      [][]byte
	histClear bool
	// painted[y] is what local row y shows. known says whether painted can be
	// trusted: Start clears the screen, so it can; Resize, Invalidate and a
	// failed write cannot.
	painted  [][]byte
	known    bool
	lastCrop int

	// Cursor state. The desired values come from the last Paint; the "on
	// screen" values are what the terminal has been told. vis is -1 when
	// unknown.
	wantX, wantY int
	wantVis      bool
	wantShape    int
	posKnown     bool
	posX, posY   int
	vis          int
	shape        int

	mirrorModes bool
	modes       [len(mirroredModes)]bool
	keyMode     int
	keypad      bool
	title       string
	titlePushed bool
	notice      string
	noticeOn    string // overlay currently on screen
}

// NewPainter returns a Painter for a local terminal of cols x rows.
func NewPainter(w io.Writer, cols, rows int) *Painter {
	p := &Painter{w: w, vis: -1, mirrorModes: true}
	p.setSize(cols, rows)
	return p
}

func (p *Painter) setSize(cols, rows int) {
	p.cols, p.rows = max(cols, 0), max(rows, 0)
	p.painted = make([][]byte, p.rows)
	p.known = false
	p.posKnown = false
	p.noticeOn = ""
}

// Start enters the alternate screen, disables autowrap, clears it and homes
// the cursor. The main screen is left as it is until SetAlt(false) or
// Scrollback need it.
func (p *Painter) Start() error {
	p.buf = append(p.buf[:0], altOn+wrapOff+resetSGR+"\x1b[2J\x1b[H"...)
	p.started = true
	p.alt, p.wantAlt = true, true
	p.blank()
	p.vis = -1
	return p.flush()
}

// blank records that the screen was just erased, so that painting only has
// to write the rows that are not blank.
func (p *Painter) blank() {
	p.painted = make([][]byte, p.rows)
	p.known = true
	p.noticeOn = ""
	p.posKnown = false
}

// ClearSaves tells the painter that erasing the screen makes the terminal
// move the rows in use to its scrollback, as tmux does. The painter then
// erases the main screen when it first takes it. Otherwise it scrolls the
// whole screen away, which keeps what was on it in every terminal but leaves
// a screen of blank rows in the scrollback of a terminal that was empty.
func (p *Painter) ClearSaves(on bool) { p.clearSaves = on }

// SetAlt selects the screen the next Paint draws on: the terminal's alternate
// screen, or its main screen, which is the one with scrollback.
func (p *Painter) SetAlt(alt bool) { p.wantAlt = alt }

// SetMirrorModes controls whether Paint mirrors the remote pane's input modes
// (mouse tracking, bracketed paste, extended keys, keypad) onto the local
// terminal. Turning it off lets a read-only viewer keep local mouse selection
// and scrolling working.
func (p *Painter) SetMirrorModes(on bool) { p.mirrorModes = on }

// ResetInputModes turns off every mirrored input mode currently enabled on the
// local terminal. It writes nothing when all modes are already off.
func (p *Painter) ResetInputModes() error {
	b := append(p.buf[:0], syncOn...)
	start := len(b)
	for i, n := range mirroredModes {
		if p.modes[i] {
			b = appendDec(b, n, false)
			p.modes[i] = false
		}
	}
	if p.keyMode != 0 {
		b = append(b, "\x1b[>4;0m"...)
		p.keyMode = 0
	}
	if p.keypad {
		b = append(b, "\x1b>"...)
		p.keypad = false
	}
	if len(b) == start {
		p.buf = b[:0]
		return nil
	}
	p.buf = append(b, syncOff...)
	return p.flush()
}

// Scrollback queues rows for the terminal's scrollback: the next Paint
// appends them, oldest first, before it draws. With clear, the scrollback the
// terminal holds is dropped first, and so are rows queued earlier. The rows
// are in the format of State.Lines and are copied.
func (p *Painter) Scrollback(rows [][]byte, clear bool) {
	if clear {
		p.hist, p.histClear = nil, true
	}
	for _, r := range rows {
		p.hist = append(p.hist, append([]byte(nil), r...))
	}
}

// Resize records a new size of the local terminal. The next Paint repaints
// everything.
func (p *Painter) Resize(cols, rows int) { p.setSize(cols, rows) }

// Invalidate forgets what is on screen. The next Paint repaints everything.
func (p *Painter) Invalidate() {
	p.setSize(p.cols, p.rows)
	p.vis = -1
}

// CropOffset returns the first remote row currently shown at local row 0.
func (p *Painter) CropOffset() int { return p.lastCrop }

// Notice shows a short one-line notice over the top-right corner, or with ""
// removes it. It stays across Paints until removed.
func (p *Painter) Notice(text string) error {
	p.notice = sanitize(text)
	if p.notice == p.noticeOn {
		return nil
	}
	if !p.known {
		// What is on screen is unknown (for example after Resize before the
		// first frame arrived): clear row 0 so an earlier overlay at another
		// width does not leave ghost text behind.
		if p.rows == 0 {
			p.noticeOn = ""
			return nil
		}
		if p.notice == "" && p.noticeOn == "" {
			return nil
		}
		p.buf = append(p.buf[:0], syncOn...)
		if p.vis != 0 {
			p.buf = append(p.buf, "\x1b[?25l"...)
			p.vis = 0
		}
		p.buf = appendCUP(p.buf, 1, 1)
		p.buf = append(p.buf, resetSGR+"\x1b[2K"...)
		if p.notice != "" {
			p.buf = p.appendNotice(p.buf)
		}
		p.noticeOn = p.notice
		p.posKnown = false
		return p.finish(len(syncOn))
	}
	want := make([][]byte, p.rows)
	copy(want, p.painted)
	return p.render(want)
}

// Paint draws s. A State equal to what is already shown writes nothing.
func (p *Painter) Paint(s *State) error {
	if s == nil {
		return nil
	}
	off := cropOffset(s.Cursor.Y, s.Rows, p.rows)
	p.lastCrop = off
	want := make([][]byte, p.rows)
	for y := range want {
		if off+y < len(s.Lines) && off+y < s.Rows {
			row := s.Lines[off+y]
			if s.Cols > p.cols && len(row) > 0 {
				row = clipRow(row, p.cols)
			}
			want[y] = row
		}
	}
	p.wantX, p.wantY = s.Cursor.X, s.Cursor.Y-off
	p.wantVis = s.Cursor.Visible && p.wantY >= 0 && p.wantY < p.rows && p.wantX >= 0 && p.wantX < p.cols
	p.wantShape = decscusr(s.Cursor)

	b := p.buf[:0]
	b = append(b, syncOn...)
	start := len(b)
	b = p.appendScreen(b)
	b = p.appendModes(b, s)
	if t := sanitize(s.Title); t != p.title {
		if !p.titlePushed {
			b = append(b, titlePush...)
			p.titlePushed = true
		}
		b = append(b, "\x1b]2;"...)
		b = append(b, t...)
		b = append(b, "\x1b\\"...)
		p.title = t
	}
	p.buf = b
	return p.renderFrom(want, start)
}

// appendScreen appends the queued scrollback changes and the switch to the
// wanted screen, and brings what the painter knows about the screen in line.
func (p *Painter) appendScreen(b []byte) []byte {
	if len(p.hist) > 0 || p.histClear {
		if p.vis != 0 {
			b = append(b, "\x1b[?25l"...)
			p.vis = 0
		}
		if p.alt {
			// Scrollback belongs to the main screen. What the pushes leave on
			// it does not matter: it is repainted when it is shown again.
			b = p.appendMain(b)
		}
		if p.histClear {
			b = append(b, clearScrollback...)
		}
		b = p.appendPush(b, p.hist)
		p.hist, p.histClear = nil, false
	}
	switch {
	case p.wantAlt && !p.alt:
		b = append(b, altOn+wrapOff+resetSGR+"\x1b[2J"...)
		p.alt = true
		p.blank()
		p.vis = -1
	case !p.wantAlt && p.alt:
		b = p.appendMain(b)
	}
	return b
}

// appendMain leaves the alternate screen. The first time, what the main
// screen showed before the painter started is moved to the scrollback.
func (p *Painter) appendMain(b []byte) []byte {
	b = append(b, altOff+wrapOff+resetSGR...)
	p.alt = false
	p.vis = -1
	if p.mainTaken {
		// The terminal brought back what the main screen showed, which later
		// pushes may have shifted: repaint all of it.
		p.known = false
		p.posKnown = false
		p.noticeOn = ""
		return b
	}
	p.mainTaken = true
	if p.clearSaves {
		b = append(b, "\x1b[2J"...)
	} else {
		b = p.appendScroll(b, p.rows)
	}
	p.blank()
	return b
}

// appendPush appends rows to the terminal's scrollback. The terminal only
// puts a row there when it scrolls off the top of the main screen, so the
// rows are painted at the top, a screen at a time, and scrolled out. A row
// the screen already shows in place is not painted again: when the remote
// pane merely scrolled, its old top rows are the new history, and all that is
// written is the line feeds.
func (p *Painter) appendPush(b []byte, rows [][]byte) []byte {
	for len(rows) > 0 && p.rows > 0 {
		n := min(len(rows), p.rows)
		for y, row := range rows[:n] {
			overlaid := y == 0 && p.noticeOn != ""
			if p.known && !overlaid && bytes.Equal(p.painted[y], row) {
				continue
			}
			b = appendCUP(b, y+1, 1)
			b = append(b, resetSGR+"\x1b[2K"...)
			if len(row) > 0 {
				b = appendRow(b, row)
				b = append(b, resetSGR+closeLink...)
			}
		}
		b = p.appendScroll(b, n)
		if p.known {
			copy(p.painted, p.painted[n:])
			for y := p.rows - n; y < p.rows; y++ {
				p.painted[y] = nil
			}
		}
		rows = rows[n:]
	}
	return b
}

// appendScroll scrolls the screen up by n rows, which moves its top n rows
// to the scrollback. A line feed in the last row does this in every terminal.
func (p *Painter) appendScroll(b []byte, n int) []byte {
	if n <= 0 || p.rows == 0 {
		return b
	}
	b = appendCUP(b, p.rows, 1)
	for range n {
		b = append(b, '\n')
	}
	p.posKnown = false
	p.noticeOn = ""
	return b
}

// cropOffset is the first remote row shown when the remote pane has remoteRows
// rows and the terminal localRows: the cursor row stays visible.
func cropOffset(cursorY, remoteRows, localRows int) int {
	return max(0, min(cursorY-localRows+1, remoteRows-localRows))
}

func (p *Painter) appendModes(b []byte, s *State) []byte {
	var on [len(mirroredModes)]bool
	var k int
	var keypad bool
	if p.mirrorModes {
		on = wantedModes(s.Modes)
		k = normalKeyMode(s.Modes.KeyMode)
		keypad = s.Modes.Keypad
	}
	for i, n := range mirroredModes {
		if on[i] != p.modes[i] {
			b = appendDec(b, n, on[i])
			p.modes[i] = on[i]
		}
	}
	if k != p.keyMode {
		b = append(b, "\x1b[>4;"...)
		b = strconv.AppendInt(b, int64(k), 10)
		b = append(b, 'm')
		p.keyMode = k
	}
	if keypad != p.keypad {
		if keypad {
			b = append(b, "\x1b="...)
		} else {
			b = append(b, "\x1b>"...)
		}
		p.keypad = keypad
	}
	return b
}

// render draws want, the intended content of each local row, and brings the
// cursor in line. The sync bracket is added here.
func (p *Painter) render(want [][]byte) error {
	p.buf = append(p.buf[:0], syncOn...)
	return p.renderFrom(want, len(p.buf))
}

// renderFrom continues the update in p.buf, whose content from index start on
// is the update body so far (mode and title changes).
func (p *Painter) renderFrom(want [][]byte, start int) error {
	b := p.buf
	moved := false
	row0 := false
	for y := 0; y < p.rows; y++ {
		dirty := !p.known || !bytes.Equal(p.painted[y], want[y])
		if y == 0 && p.notice != p.noticeOn {
			dirty = true
		}
		if !dirty {
			continue
		}
		if !moved && p.vis != 0 {
			b = append(b, "\x1b[?25l"...)
			p.vis = 0
		}
		moved = true
		row0 = row0 || y == 0
		b = appendCUP(b, y+1, 1)
		b = append(b, resetSGR+"\x1b[2K"...)
		if row := want[y]; len(row) > 0 {
			b = appendRow(b, row)
			b = append(b, resetSGR+closeLink...)
		}
		p.painted[y] = append(p.painted[y][:0], want[y]...)
	}
	p.known = true
	if row0 && p.notice != "" {
		b = p.appendNotice(b)
		moved = true
	}
	if p.rows > 0 {
		p.noticeOn = p.notice
	}
	if moved {
		p.posKnown = false
	}

	p.buf = b
	return p.finish(start)
}

// finish appends cursor placement, shape and visibility to p.buf, closes the
// sync bracket and writes. start is where the update body begins; when nothing
// beyond the opener was added nothing is written.
func (p *Painter) finish(start int) error {
	b := p.buf
	if !p.wantVis {
		p.posKnown = false
	} else if !p.posKnown || p.posX != p.wantX || p.posY != p.wantY {
		b = appendCUP(b, p.wantY+1, p.wantX+1)
		p.posX, p.posY, p.posKnown = p.wantX, p.wantY, true
	}
	if p.shape != p.wantShape {
		b = appendDECSCUSR(b, p.wantShape)
		p.shape = p.wantShape
	}
	if v := boolInt(p.wantVis); p.vis != v {
		b = appendDec(b, 25, p.wantVis)
		p.vis = v
	}

	if len(b) == start {
		// Nothing but the sync opener: the terminal is already up to date.
		p.buf = b[:start-len(syncOn)]
		return nil
	}
	b = append(b, syncOff...)
	p.buf = b
	return p.flush()
}

// appendRow appends row without the line breaks that would break absolute
// addressing. tmux never emits them in a row; this is a guard.
func appendRow(b, row []byte) []byte {
	if bytes.ContainsAny(row, "\r\n") {
		for _, c := range row {
			if c != '\r' && c != '\n' {
				b = append(b, c)
			}
		}
		return b
	}
	return append(b, row...)
}

func (p *Painter) appendNotice(b []byte) []byte {
	text, width := trimLeftWidth(p.notice, p.cols)
	if width == 0 {
		return b
	}
	b = appendCUP(b, 1, p.cols-width+1)
	b = append(b, "\x1b[0;7m"...)
	b = append(b, text...)
	return append(b, resetSGR...)
}

func appendDECSCUSR(b []byte, n int) []byte {
	b = append(b, "\x1b["...)
	b = strconv.AppendInt(b, int64(n), 10)
	return append(b, " q"...)
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// flush writes the buffer in one call. After a failed write the terminal's
// state is unknown, so everything is repainted next time.
func (p *Painter) flush() error {
	if len(p.buf) == 0 {
		return nil
	}
	_, err := p.w.Write(p.buf)
	if err != nil {
		p.Invalidate()
	}
	return err
}

// Stop undoes everything Start and Paint set, restores the window title if
// Paint changed it, and leaves the alternate screen. It is safe without a
// prior Paint and safe to call twice. Rows queued for the scrollback and not
// painted yet are dropped.
func (p *Painter) Stop() error {
	if !p.started {
		return nil
	}
	p.started = false
	b := append(p.buf[:0], resetSGR+closeLink...)
	for i, n := range mirroredModes {
		if p.modes[i] {
			b = appendDec(b, n, false)
			p.modes[i] = false
		}
	}
	if p.keyMode != 0 {
		b = append(b, "\x1b[>4;0m"...)
		p.keyMode = 0
	}
	if p.keypad {
		b = append(b, "\x1b>"...)
		p.keypad = false
	}
	if p.shape != 0 {
		b = appendDECSCUSR(b, 0)
		p.shape = 0
	}
	if !p.alt && p.noticeOn != "" && p.rows > 0 {
		// Leaving the alternate screen takes a notice away with it. On the
		// main screen it would stay, and scroll into the scrollback later.
		b = appendCUP(b, 1, 1)
		b = append(b, resetSGR+"\x1b[2K"...)
		if p.known && len(p.painted[0]) > 0 {
			b = appendRow(b, p.painted[0])
			b = append(b, resetSGR+closeLink...)
		}
	}
	if p.titlePushed {
		b = append(b, titlePop...)
		p.titlePushed = false
		p.title = ""
	}
	b = append(b, "\x1b[?25h\x1b[?7h"...)
	// last is the lowest row of the main screen that is in use, when known.
	last, lastKnown := -1, p.known && !p.alt
	if p.alt {
		b = append(b, altOff...)
		p.alt = false
	}
	if p.mainTaken && p.rows > 0 {
		// The remote pane's last screen stays, as the output of a program
		// that ran here would, and whatever is printed next goes below it.
		for y, row := range p.painted {
			if len(row) > 0 {
				last = y
			}
		}
		// Autowrap again, for a terminal that keeps it per screen.
		b = append(b, "\x1b[?7h"...)
		if lastKnown && last+1 < p.rows {
			b = appendCUP(b, last+2, 1)
		} else {
			b = appendCUP(b, p.rows, 1)
			b = append(b, "\r\n"...)
		}
	}
	p.buf = b
	p.hist, p.histClear = nil, false
	p.vis = 1
	p.known = false
	p.posKnown = false
	p.noticeOn = ""
	return p.flush()
}
