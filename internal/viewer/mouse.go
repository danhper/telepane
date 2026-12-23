package viewer

import (
	"bytes"
	"slices"
	"strconv"
)

// hasMouseMode reports whether any terminal mouse tracking mode is active.
func hasMouseMode(private []int) bool {
	return slices.Contains(private, 1000) || slices.Contains(private, 1002) || slices.Contains(private, 1003)
}

// adjustMouseY shifts the Y coordinate of mouse tracking sequences in chunk by
// +off when the remote pane is vertically cropped on the local terminal. It
// handles SGR 1006 (\x1b[<Cb;Cx;CyM/m) and X10/normal (\x1b[M + 3 bytes)
// encodings and leaves all other bytes untouched.
func adjustMouseY(chunk []byte, off, maxRows int) []byte {
	if off <= 0 || maxRows <= 0 || !bytes.Contains(chunk, []byte("\x1b[")) {
		return chunk
	}
	var out []byte
	copied := 0
	for i := 0; i < len(chunk); {
		if i+2 < len(chunk) && chunk[i] == 0x1b && chunk[i+1] == '[' {
			if chunk[i+2] == '<' {
				if end, repl, ok := shiftSGRMouse(chunk[i:], off, maxRows); ok {
					if out == nil {
						out = make([]byte, 0, len(chunk)+8)
					}
					out = append(out, chunk[copied:i]...)
					out = append(out, repl...)
					i += end
					copied = i
					continue
				}
			} else if chunk[i+2] == 'M' && i+5 < len(chunk) {
				cy := int(chunk[i+5]) - 32
				if cy >= 1 {
					ny := min(cy+off, maxRows)
					if ny+32 <= 255 {
						if out == nil {
							out = make([]byte, 0, len(chunk))
						}
						out = append(out, chunk[copied:i+5]...)
						out = append(out, byte(ny+32))
						i += 6
						copied = i
						continue
					}
				}
			}
		}
		i++
	}
	if out == nil {
		return chunk
	}
	return append(out, chunk[copied:]...)
}

// shiftSGRMouse parses \x1b[<Cb;Cx;CyM or \x1b[<Cb;Cx;Cym at the start of b
// and returns the consumed length and rewritten sequence with Cy shifted by off.
func shiftSGRMouse(b []byte, off, maxRows int) (int, []byte, bool) {
	// Minimum valid sequence: \x1b[<0;1;1M (9 bytes).
	if len(b) < 9 || b[0] != 0x1b || b[1] != '[' || b[2] != '<' {
		return 0, nil, false
	}
	// Find terminator 'M' or 'm', allowing only digits and ';' in between.
	termIdx := -1
	semi1, semi2 := -1, -1
	for i := 3; i < len(b) && i < 32; i++ {
		c := b[i]
		switch {
		case c >= '0' && c <= '9':
		case c == ';':
			if semi1 < 0 {
				semi1 = i
			} else if semi2 < 0 {
				semi2 = i
			} else {
				return 0, nil, false
			}
		case c == 'M' || c == 'm':
			termIdx = i
		default:
			return 0, nil, false
		}
		if termIdx >= 0 {
			break
		}
	}
	if termIdx < 0 || semi1 < 0 || semi2 < 0 || semi2+1 >= termIdx {
		return 0, nil, false
	}
	y, err := strconv.Atoi(string(b[semi2+1 : termIdx]))
	if err != nil || y < 1 {
		return 0, nil, false
	}
	ny := min(y+off, maxRows)
	repl := make([]byte, 0, termIdx+4)
	repl = append(repl, b[:semi2+1]...)
	repl = strconv.AppendInt(repl, int64(ny), 10)
	repl = append(repl, b[termIdx])
	return termIdx + 1, repl, true
}
