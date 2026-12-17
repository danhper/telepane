package tmuxctl

import (
	"bytes"
	"encoding/base64"
	"time"
)

// SignalKind says what a program in a pane asked of its terminal.
type SignalKind int

// Signal kinds.
const (
	// SignalBell is a BEL that rang, not one that ended an escape sequence.
	SignalBell SignalKind = iota + 1
	// SignalClipboard is an OSC 52 that sets the clipboard; Data holds the
	// decoded content.
	SignalClipboard
)

// Signal is something a program in a pane asked of its terminal that a
// capture of the screen does not show.
type Signal struct {
	Kind SignalKind
	Data []byte
}

const (
	// MaxClipboard bounds the decoded content of one OSC 52. Larger ones are
	// dropped whole, never cut.
	MaxClipboard = 1 << 20
	// maxOSC52 bounds the bytes of one OSC 52 kept while it arrives: the
	// base64 of MaxClipboard bytes and room for the selection parameter.
	maxOSC52 = (MaxClipboard+2)/3*4 + 64
	// BellInterval is the shortest time between two bells reported.
	BellInterval = 500 * time.Millisecond
)

type scanState uint8

const (
	stGround scanState = iota
	stEsc
	stOSC
	stOSCEsc
	stString    // DCS, SOS, PM, APC or a tmux title: data up to ST
	stStringEsc // ESC inside a string
)

// scanner follows the raw output of a pane and reports OSC 52 and bells. It
// is not a terminal parser: it knows just enough of the escape sequence
// grammar to tell a BEL that rings from one that ends a string, and an OSC 52
// from other text. Sequences may be split across calls to feed at any byte.
// Memory is bounded by maxOSC52.
type scanner struct {
	state scanState
	// belEnds reports that BEL ends the current string (OSC, APC, a tmux
	// title) instead of being data in it (DCS, SOS, PM).
	belEnds bool

	// While in an OSC: hdr is its first bytes, until it is known whether it
	// is an OSC 52; then is52 and decided are set.
	hdr     []byte
	decided bool
	is52    bool
	payload []byte
	over    bool // the OSC 52 is too large and is being skipped

	lastBell time.Time
	emit     func(Signal)
}

var osc52Prefix = []byte("52;")

// feed scans p, output of the pane at now.
func (s *scanner) feed(p []byte, now time.Time) {
	for i := 0; i < len(p); i++ {
		b := p[i]
		switch s.state {
		case stGround:
			switch b {
			case 0x1b:
				s.state = stEsc
			case 0x07:
				s.bell(now)
			}
		case stEsc:
			s.escape(b, now)
		case stOSC:
			switch b {
			case 0x07:
				s.endOSC()
				s.state = stGround
			case 0x1b:
				s.state = stOSCEsc
			case 0x18, 0x1a:
				s.resetOSC()
				s.state = stGround
			default:
				if b >= 0x20 {
					s.oscByte(b)
				}
			}
		case stOSCEsc:
			if b == '\\' {
				s.endOSC()
				s.state = stGround
				continue
			}
			// Any other byte cancels the OSC; the ESC starts a new sequence.
			s.resetOSC()
			s.escape(b, now)
		case stString:
			switch {
			case b == 0x1b:
				s.state = stStringEsc
			case b == 0x07 && s.belEnds, b == 0x18, b == 0x1a:
				s.state = stGround
			}
		case stStringEsc:
			if b == '\\' {
				s.state = stGround
				continue
			}
			s.escape(b, now)
		}
	}
}

// escape handles the byte after an ESC.
func (s *scanner) escape(b byte, now time.Time) {
	switch b {
	case ']':
		s.state = stOSC
		s.resetOSC()
	case 'P', 'X', '^':
		s.state, s.belEnds = stString, false
	case '_', 'k':
		s.state, s.belEnds = stString, true
	case 0x1b:
		s.state = stEsc
	case 0x07:
		// A C0 control in an escape sequence is executed and the sequence
		// goes on: this one rings.
		s.bell(now)
		s.state = stEsc
	default:
		s.state = stGround
	}
}

func (s *scanner) bell(now time.Time) {
	if !s.lastBell.IsZero() && now.Sub(s.lastBell) < BellInterval {
		return
	}
	s.lastBell = now
	s.emit(Signal{Kind: SignalBell})
}

func (s *scanner) resetOSC() {
	s.hdr = s.hdr[:0]
	s.decided, s.is52, s.over = false, false, false
	s.payload = nil
}

func (s *scanner) oscByte(b byte) {
	if !s.decided {
		s.hdr = append(s.hdr, b)
		if !bytes.HasPrefix(osc52Prefix, s.hdr) {
			s.decided = true
			return
		}
		if len(s.hdr) == len(osc52Prefix) {
			s.decided, s.is52 = true, true
		}
		return
	}
	if !s.is52 || s.over {
		return
	}
	if len(s.payload) >= maxOSC52 {
		s.over, s.payload = true, nil
		return
	}
	s.payload = append(s.payload, b)
}

// endOSC reports a complete OSC 52 that sets the clipboard. Queries ("?"),
// payloads that are not base64 and empty ones are ignored.
func (s *scanner) endOSC() {
	defer s.resetOSC()
	if !s.is52 || s.over {
		return
	}
	_, data, ok := bytes.Cut(s.payload, []byte(";"))
	if !ok || len(data) == 0 || string(data) == "?" {
		return
	}
	dec := base64.StdEncoding
	if len(data)%4 != 0 {
		dec = base64.RawStdEncoding
		data = bytes.TrimRight(data, "=")
	}
	out := make([]byte, dec.DecodedLen(len(data)))
	n, err := dec.Decode(out, data)
	if err != nil || n == 0 || n > MaxClipboard {
		return
	}
	s.emit(Signal{Kind: SignalClipboard, Data: out[:n]})
}

// unescaper undoes the escaping of control mode's %output: tmux writes every
// byte below 0x20 and the backslash as a backslash and three octal digits,
// and every other byte as it is (control_append_data). An escape may be
// split across calls.
type unescaper struct {
	digits int // octal digits of the current escape read so far, -1 for none
	val    byte
	out    []byte
}

func newUnescaper() *unescaper { return &unescaper{digits: -1} }

// decode returns the raw bytes p stands for. The result is valid until the
// next call.
func (u *unescaper) decode(p []byte) []byte {
	u.out = u.out[:0]
	for _, b := range p {
		switch {
		case u.digits < 0 && b == '\\':
			u.digits, u.val = 0, 0
		case u.digits < 0:
			u.out = append(u.out, b)
		case b >= '0' && b <= '7':
			u.val = u.val<<3 | (b - '0')
			u.digits++
			if u.digits == 3 {
				u.out = append(u.out, u.val)
				u.digits = -1
			}
		default:
			// Not an escape tmux writes; keep the byte and move on.
			u.digits = -1
			u.out = append(u.out, b)
		}
	}
	return u.out
}
