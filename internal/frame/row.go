package frame

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// Cell is one display column of a captured terminal row.
type Cell struct {
	// Text holds the rune (plus any trailing combining marks) occupying this
	// cell, or "" for an unwritten blank cell or the trailing half of a wide
	// rune.
	Text string
	// Width is 1 for narrow/blank cells, 2 for the leading cell of a wide
	// rune, and 0 for the trailing continuation cell of a wide rune.
	Width int
	// SGR holds the cumulative SGR escape sequences active on this cell,
	// starting from default attributes.
	SGR string
	// Link holds the active OSC 8 hyperlink opener sequence, or "" when none.
	Link string
}

// Blank reports whether c holds no visible text (empty or ASCII space).
func (c Cell) Blank() bool {
	return c.Width != 0 && (c.Text == "" || c.Text == " ")
}

// RowCells parses a tmux-captured row (starting from default attributes) into
// cols display cells. Trailing unwritten columns are returned as blank Width-1
// cells with default attributes.
func RowCells(row []byte, cols int) []Cell {
	if cols <= 0 {
		return nil
	}
	cells := make([]Cell, cols)
	for i := range cells {
		cells[i].Width = 1
	}
	var curSGR, curLink string
	col := 0
	lastCell := -1
	for i := 0; i < len(row); {
		b := row[i]
		if b == '\r' || b == '\n' {
			i++
			continue
		}
		if b == 0x1b {
			end := skipEscape(row, i)
			seq := row[i:end]
			if isSGR(seq) {
				curSGR = applySGR(curSGR, string(seq))
			} else if link, ok := parseOSC8(seq); ok {
				curLink = link
			}
			i = end
			continue
		}
		if b == '\t' {
			next := min((col/8+1)*8, cols)
			for col < next {
				cells[col] = Cell{Width: 1, SGR: curSGR, Link: curLink}
				lastCell = col
				col++
			}
			i++
			continue
		}
		if b < 0x80 {
			if b < 0x20 || b == 0x7f {
				i++
				continue
			}
			if col >= cols {
				break
			}
			cells[col] = Cell{Text: string(b), Width: 1, SGR: curSGR, Link: curLink}
			lastCell = col
			col++
			i++
			continue
		}
		r, sz := utf8.DecodeRune(row[i:])
		w := runeWidth(r)
		if w == 0 {
			if lastCell >= 0 {
				cells[lastCell].Text += string(row[i : i+sz])
			}
			i += sz
			continue
		}
		if col+w > cols {
			break
		}
		cells[col] = Cell{Text: string(row[i : i+sz]), Width: w, SGR: curSGR, Link: curLink}
		lastCell = col
		if w == 2 {
			cells[col+1] = Cell{Width: 0, SGR: curSGR, Link: curLink}
		}
		col += w
		i += sz
	}
	return cells
}

// RenderRow encodes cells back into a self-contained tmux-style row starting
// from default attributes. Trailing blank cells with default attributes are
// omitted.
func RenderRow(cells []Cell) []byte {
	end := len(cells)
	for end > 0 {
		c := cells[end-1]
		if c.Width == 0 {
			break
		}
		if c.Blank() && c.SGR == "" && c.Link == "" {
			end--
			continue
		}
		break
	}
	if end == 0 {
		return nil
	}
	out := make([]byte, 0, end*2)
	var curSGR, curLink string
	for i := 0; i < end; i++ {
		c := cells[i]
		if c.Width == 0 {
			continue
		}
		if c.Link != curLink {
			if curLink != "" {
				out = append(out, closeLink...)
			}
			if c.Link != "" {
				out = append(out, c.Link...)
			}
			curLink = c.Link
		}
		if c.SGR != curSGR {
			if curSGR != "" {
				out = append(out, resetSGR...)
			}
			if c.SGR != "" {
				out = append(out, c.SGR...)
			}
			curSGR = c.SGR
		}
		if c.Text == "" {
			out = append(out, ' ')
		} else {
			out = append(out, c.Text...)
		}
	}
	if curLink != "" {
		out = append(out, closeLink...)
	}
	if curSGR != "" {
		out = append(out, resetSGR...)
	}
	return out
}

// RuneWidth returns the display width (0, 1, or 2) of r.
func RuneWidth(r rune) int { return runeWidth(r) }

// isSGR reports whether seq is a CSI SGR sequence (\x1b[...m).
func isSGR(seq []byte) bool {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	for _, b := range seq[2 : len(seq)-1] {
		if (b < '0' || b > '9') && b != ';' && b != ':' {
			return false
		}
	}
	return true
}

// applySGR folds seq into curSGR, clearing earlier sequences whenever seq
// begins with a full reset (\x1b[m, \x1b[0m, or \x1b[0;...m).
func applySGR(curSGR, seq string) string {
	params := seq[2 : len(seq)-1]
	switch {
	case params == "" || params == "0":
		return ""
	case strings.HasPrefix(params, "0;"):
		return "\x1b[" + params[2:] + "m"
	default:
		return curSGR + seq
	}
}

// parseOSC8 recognizes an OSC 8 hyperlink sequence (\x1b]8;params;uri\x07 or
// \x1b]8;params;uri\x1b\\). It returns the normalized opener sequence (or ""
// when closing the link) and true if seq was an OSC 8 sequence.
func parseOSC8(seq []byte) (string, bool) {
	if len(seq) < 6 || !bytes.HasPrefix(seq, []byte("\x1b]8;")) {
		return "", false
	}
	body := seq[4:]
	switch {
	case bytes.HasSuffix(body, []byte("\x1b\\")):
		body = body[:len(body)-2]
	case bytes.HasSuffix(body, []byte{0x07}):
		body = body[:len(body)-1]
	default:
		return "", false
	}
	semi := bytes.IndexByte(body, ';')
	if semi < 0 {
		return "", false
	}
	if semi+1 >= len(body) {
		return "", true
	}
	return string(seq), true
}
