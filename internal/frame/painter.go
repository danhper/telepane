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
)

// Painter draws States onto a terminal by writing escape sequences to w. It
// remembers what it painted and writes only what changed. It is not safe for
// concurrent use.
type Painter struct {
	w          io.Writer
	cols, rows int
	buf        []byte

	started bool
	// painted[y] is what local row y shows. known says whether painted can be
	// trusted: Start clears the screen, so it can; Resize, Invalidate and a
	// failed write cannot.
	painted [][]byte
	known   bool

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

	modes    [len(mirroredModes)]bool
	keyMode  int
	keypad   bool
	title    string
	notice   string
	noticeOn string // overlay currently on screen
}

// NewPainter returns a Painter for a local terminal of cols x rows.
func NewPainter(w io.Writer, cols, rows int) *Painter {
	p := &Painter{w: w, vis: -1}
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
// the cursor.
func (p *Painter) Start() error {
	p.buf = append(p.buf[:0], "\x1b[?1049h\x1b[?7l"+resetSGR+"\x1b[2J\x1b[H"...)
	p.started = true
	// The screen is blank now, so painting only has to write non-blank rows.
	p.painted = make([][]byte, p.rows)
	p.known = true
	p.noticeOn = ""
	p.posKnown = false
	p.vis = -1
	return p.flush()
}

// Resize records a new size of the local terminal. The next Paint repaints
// everything.
func (p *Painter) Resize(cols, rows int) { p.setSize(cols, rows) }

// Invalidate forgets what is on screen. The next Paint repaints everything.
func (p *Painter) Invalidate() {
	p.setSize(p.cols, p.rows)
	p.vis = -1
}

// Notice shows a short one-line notice over the top-right corner, or with ""
// removes it. It stays across Paints until removed.
func (p *Painter) Notice(text string) error {
	p.notice = sanitize(text)
	if p.notice == p.noticeOn {
		return nil
	}
	if !p.known {
		// What is on screen is unknown, so only the overlay can be drawn; the
		// next Paint repaints row 0 and redraws it.
		if p.rows == 0 || p.notice == "" {
			p.noticeOn = ""
			return nil
		}
		p.buf = append(p.buf[:0], syncOn...)
		if p.vis != 0 {
			p.buf = append(p.buf, "\x1b[?25l"...)
			p.vis = 0
		}
		p.buf = p.appendNotice(p.buf)
		p.noticeOn = p.notice
		p.posKnown = false
		return p.finish(len(syncOn))
	}
	want := make([][]byte, p.rows)
	if p.known {
		copy(want, p.painted)
	}
	return p.render(want)
}

// Paint draws s. A State equal to what is already shown writes nothing.
func (p *Painter) Paint(s *State) error {
	if s == nil {
		return nil
	}
	off := cropOffset(s.Cursor.Y, s.Rows, p.rows)
	want := make([][]byte, p.rows)
	for y := range want {
		if off+y < len(s.Lines) && off+y < s.Rows {
			want[y] = s.Lines[off+y]
		}
	}
	p.wantX, p.wantY = s.Cursor.X, s.Cursor.Y-off
	p.wantVis = s.Cursor.Visible && p.wantY >= 0 && p.wantY < p.rows && p.wantX >= 0 && p.wantX < p.cols
	p.wantShape = decscusr(s.Cursor)

	b := p.buf[:0]
	b = append(b, syncOn...)
	start := len(b)
	b = p.appendModes(b, s)
	if t := sanitize(s.Title); t != p.title {
		b = append(b, "\x1b]2;"...)
		b = append(b, t...)
		b = append(b, "\x1b\\"...)
		p.title = t
	}
	p.buf = b
	return p.renderFrom(want, start)
}

// cropOffset is the first remote row shown when the remote pane has remoteRows
// rows and the terminal localRows: the cursor row stays visible.
func cropOffset(cursorY, remoteRows, localRows int) int {
	return max(0, min(cursorY-localRows+1, remoteRows-localRows))
}

func (p *Painter) appendModes(b []byte, s *State) []byte {
	on := wantedModes(s.Modes)
	for i, n := range mirroredModes {
		if on[i] != p.modes[i] {
			b = appendDec(b, n, on[i])
			p.modes[i] = on[i]
		}
	}
	if k := normalKeyMode(s.Modes.KeyMode); k != p.keyMode {
		b = append(b, "\x1b[>4;"...)
		b = strconv.AppendInt(b, int64(k), 10)
		b = append(b, 'm')
		p.keyMode = k
	}
	if s.Modes.Keypad != p.keypad {
		if s.Modes.Keypad {
			b = append(b, "\x1b="...)
		} else {
			b = append(b, "\x1b>"...)
		}
		p.keypad = s.Modes.Keypad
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
	text := []rune(p.notice)
	if len(text) > p.cols {
		text = text[len(text)-p.cols:]
	}
	if len(text) == 0 {
		return b
	}
	b = appendCUP(b, 1, p.cols-len(text)+1)
	b = append(b, "\x1b[0;7m"...)
	b = append(b, string(text)...)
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

// Stop undoes everything Start and Paint set and leaves the alternate screen.
// It is safe without a prior Paint and safe to call twice. The window title is
// left as the last Paint set it, since a terminal cannot be asked for the old
// one.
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
	b = append(b, "\x1b[?25h\x1b[?7h\x1b[?1049l"...)
	p.buf = b
	p.vis = 1
	p.known = false
	p.posKnown = false
	p.noticeOn = ""
	return p.flush()
}
