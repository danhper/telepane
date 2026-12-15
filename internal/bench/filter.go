package bench

// Filter reduces a terminal output stream to the bytes that can belong to a
// benchmark token: lower case letters, digits and '.'. Everything else is
// dropped, including all escape sequences, so that cursor movement, colours
// and the way a program chooses to redraw a row do not matter.
//
// The load program only repaints with upper case letters and punctuation, so
// after filtering, the stream is the typed text and nothing else. Whether the
// path redraws the whole input row on every key (telepane) or sends only the
// new character (tmux), the filtered stream ends with the token once its last
// byte has arrived: "k017." in the second case, "kk0k01k017k017." in the first.
// A token is complete when the filtered stream contains it contiguously.
//
// A Filter keeps its parser state between calls, since reads split escape
// sequences anywhere.
type Filter struct{ state fstate }

type fstate uint8

const (
	fText   fstate = iota
	fEsc           // after ESC
	fCSI           // inside CSI ... final
	fString        // inside OSC, DCS, APC, PM, SOS or a tmux title, until BEL or ST
	fStrEsc        // ESC inside a string, maybe the ST
	fInter         // after ESC and an intermediate byte, one final byte left
)

// IsTokenByte reports whether b may appear in a token.
func IsTokenByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '.'
}

// Append filters p and appends the surviving bytes to dst.
func (f *Filter) Append(dst, p []byte) []byte {
	for _, b := range p {
		switch f.state {
		case fText:
			if b == 0x1b {
				f.state = fEsc
			} else if IsTokenByte(b) {
				dst = append(dst, b)
			}
		case fEsc:
			switch {
			case b == '[':
				f.state = fCSI
			case b == ']' || b == 'P' || b == '_' || b == '^' || b == 'X' || b == 'k':
				f.state = fString
			case b >= 0x20 && b <= 0x2f:
				f.state = fInter
			case b == 0x1b:
				// stay
			default:
				f.state = fText
			}
		case fCSI:
			if b >= 0x40 && b <= 0x7e {
				f.state = fText
			} else if b == 0x1b {
				f.state = fEsc
			}
		case fString:
			switch b {
			case 0x07:
				f.state = fText
			case 0x1b:
				f.state = fStrEsc
			}
		case fStrEsc:
			if b == '\\' {
				f.state = fText
			} else {
				f.state = fString
			}
		case fInter:
			if b < 0x20 || b > 0x2f {
				f.state = fText
			}
		}
	}
	return dst
}
