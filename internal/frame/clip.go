package frame

import (
	"unicode"
	"unicode/utf8"
)

// clipRow truncates a captured terminal row to at most maxCols display cells
// while keeping ANSI escape sequences intact up to the cutoff and stripping
// stray CR/LF bytes. Because Painter appends SGR reset and OSC 8 close after
// each row, stopping at the cutoff leaves no dangling attributes.
func clipRow(row []byte, maxCols int) []byte {
	if maxCols <= 0 || len(row) == 0 {
		return nil
	}
	out := make([]byte, 0, len(row))
	col := 0
	for i := 0; i < len(row); {
		b := row[i]
		if b == '\r' || b == '\n' {
			i++
			continue
		}
		if b == 0x1b {
			end := skipEscape(row, i)
			out = append(out, row[i:end]...)
			i = end
			continue
		}
		if b == '\t' {
			next := (col/8 + 1) * 8
			if next <= maxCols {
				out = append(out, '\t')
				col = next
				i++
				continue
			}
			for col < maxCols {
				out = append(out, ' ')
				col++
			}
			break
		}
		if b < 0x80 {
			if b < 0x20 || b == 0x7f {
				// Non-printing control byte.
				out = append(out, b)
				i++
				continue
			}
			if col+1 > maxCols {
				break
			}
			out = append(out, b)
			col++
			i++
			continue
		}
		r, sz := utf8.DecodeRune(row[i:])
		w := runeWidth(r)
		if w > 0 && col+w > maxCols {
			break
		}
		out = append(out, row[i:i+sz]...)
		col += w
		i += sz
	}
	return out
}

// skipEscape returns the index immediately after the escape sequence starting
// at row[i] == 0x1b.
func skipEscape(row []byte, i int) int {
	n := len(row)
	if i+1 >= n {
		return n
	}
	switch row[i+1] {
	case '[': // CSI: params 0x30..0x3f, intermediates 0x20..0x2f, final 0x40..0x7e
		j := i + 2
		for j < n && row[j] >= 0x20 && row[j] <= 0x3f {
			j++
		}
		if j < n {
			j++
		}
		return j
	case ']': // OSC: ends at BEL or ST (ESC \)
		j := i + 2
		for j < n {
			if row[j] == 0x07 {
				return j + 1
			}
			if row[j] == 0x1b && j+1 < n && row[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return n
	case 'P', 'X', '^', '_': // DCS, SOS, PM, APC: ends at ST (ESC \)
		j := i + 2
		for j < n {
			if row[j] == 0x1b && j+1 < n && row[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return n
	default:
		// Standard 2-byte ESC sequence, optionally preceded by intermediates 0x20..0x2f.
		j := i + 1
		for j < n && row[j] >= 0x20 && row[j] <= 0x2f {
			j++
		}
		if j < n {
			j++
		}
		return j
	}
}

// trimLeftWidth keeps the trailing suffix of s that fits within maxCols display
// cells and returns both the suffix and its display width.
func trimLeftWidth(s string, maxCols int) (string, int) {
	if maxCols <= 0 || s == "" {
		return "", 0
	}
	runes := []rune(s)
	width := 0
	start := len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		w := runeWidth(runes[i])
		if width+w > maxCols {
			break
		}
		width += w
		start = i
	}
	return string(runes[start:]), width
}

// runeWidth returns the terminal cell width (0, 1, or 2) of r.
func runeWidth(r rune) int {
	if r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if r < 0x1100 {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
			return 0
		}
		return 1
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isWide(r) {
		return 2
	}
	return 1
}

// isWide reports whether r occupies two cells in East Asian / emoji terminal
// grids (Unicode East_Asian_Width W/F and common emoji blocks).
func isWide(r rune) bool {
	return (r >= 0x1100 && r <= 0x115f) ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x231a && r <= 0x231b) ||
		(r >= 0x23e9 && r <= 0x23f3) ||
		(r >= 0x23f8 && r <= 0x23fa) ||
		(r >= 0x25fd && r <= 0x25fe) ||
		(r >= 0x2614 && r <= 0x2615) ||
		(r >= 0x2648 && r <= 0x2653) ||
		r == 0x267f || r == 0x2693 || r == 0x26a1 ||
		(r >= 0x26aa && r <= 0x26ab) ||
		(r >= 0x26bd && r <= 0x26be) ||
		(r >= 0x26c4 && r <= 0x26c5) ||
		r == 0x26ce || r == 0x26d4 || r == 0x26ea ||
		(r >= 0x26f2 && r <= 0x26f3) ||
		r == 0x26f5 || r == 0x26fa || r == 0x26fd ||
		r == 0x2705 || (r >= 0x270a && r <= 0x270b) ||
		r == 0x2728 || r == 0x274c || r == 0x274e ||
		(r >= 0x2753 && r <= 0x2755) || r == 0x2757 ||
		(r >= 0x2795 && r <= 0x2797) || r == 0x27b0 || r == 0x27bf ||
		(r >= 0x2b1b && r <= 0x2b1c) || r == 0x2b50 || r == 0x2b55 ||
		(r >= 0x2e80 && r <= 0x303e) ||
		(r >= 0x3041 && r <= 0x33ff) ||
		(r >= 0x3400 && r <= 0x4dbf) ||
		(r >= 0x4e00 && r <= 0xa4cf) ||
		(r >= 0xa960 && r <= 0xa97c) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff01 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f004 && r <= 0x1f0cf) ||
		(r >= 0x1f18e && r <= 0x1f1ff) ||
		(r >= 0x1f200 && r <= 0x1f2ff) ||
		(r >= 0x1f300 && r <= 0x1f64f) ||
		(r >= 0x1f680 && r <= 0x1f6ff) ||
		(r >= 0x1f900 && r <= 0x1f9ff) ||
		(r >= 0x1fa70 && r <= 0x1faff) ||
		(r >= 0x20000 && r <= 0x2fffd) ||
		(r >= 0x30000 && r <= 0x3fffd)
}
