package frame

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/danhper/telepane/internal/wire"
)

// mirroredModes are the DEC private modes the painter copies from the remote
// pane onto the local terminal, in the order they are emitted. They are the
// ones that change how the local terminal encodes keys and mouse events or
// reports focus and paste.
var mirroredModes = [...]int{1, 1000, 1002, 1003, 1004, 1005, 1006, 2004, 2031}

// wantedModes returns which of mirroredModes are set in m, as a bit per index.
func wantedModes(m wire.Modes) (on [len(mirroredModes)]bool) {
	for _, n := range m.Private {
		for i, mm := range mirroredModes {
			if mm == n {
				on[i] = true
			}
		}
	}
	return on
}

func normalKeyMode(k int) int {
	if k == wire.KeyModeExt1 || k == wire.KeyModeExt2 {
		return k
	}
	return wire.KeyModeLegacy
}

// decscusr returns the DECSCUSR parameter for a cursor.
func decscusr(c wire.Cursor) int {
	var base int
	switch c.Shape {
	case wire.CursorBlock:
		base = 1
	case wire.CursorUnderline:
		base = 3
	case wire.CursorBar:
		base = 5
	default:
		return 0
	}
	if !c.Blink {
		base++
	}
	return base
}

func appendDec(b []byte, n int, set bool) []byte {
	b = append(b, "\x1b[?"...)
	b = strconv.AppendInt(b, int64(n), 10)
	if set {
		return append(b, 'h')
	}
	return append(b, 'l')
}

func appendCUP(b []byte, row, col int) []byte {
	b = append(b, "\x1b["...)
	b = strconv.AppendInt(b, int64(row), 10)
	b = append(b, ';')
	b = strconv.AppendInt(b, int64(col), 10)
	return append(b, 'H')
}

// sanitize drops control characters, which would otherwise end an OSC string
// early or inject sequences.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
