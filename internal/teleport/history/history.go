// Package history carries a tmux pane's scrollback to another terminal.
//
// tmux has no command that loads rows into a pane's history: the only way in
// is for rows to scroll off the top of the pane's main screen. So the source
// side captures the pane as bytes (Capture) and the target side writes them to
// its terminal before it starts the real program (Replay).
package history

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/danhper/telepane/internal/tmuxctl"
)

const (
	sgrReset  = "\x1b[0m"
	linkClose = "\x1b]8;;\x1b\\"
)

var paneRE = regexp.MustCompile(`^%[0-9]+$`)

// captureFormat gives the cursor row (0 on the alternate screen, which has
// no cursor of interest) and the size of the history, for the same instant as
// the capture that follows it in the same tmux invocation.
const captureFormat = "#{?alternate_on,0,#{cursor_y}} #{history_size}"

// captureEnd is the last row to capture: the row above the cursor, or the last
// history row (-1) when the cursor is on the first row or the pane is on its
// alternate screen. tmux expands formats in -E when the command runs.
const captureEnd = "#{?alternate_on,-1,#{e|-:#{cursor_y},1}}"

// Capture returns what the pane holds above its cursor row: every history row and the screen rows above the cursor,
// as bytes that reproduce it when written to a terminal. When the pane is on its alternate screen only the history is
// returned. The result is at most maxBytes long: the oldest lines are dropped to fit. Empty when there is nothing.
func Capture(ctx context.Context, t tmuxctl.Target, pane string, maxBytes int) ([]byte, error) {
	if !paneRE.MatchString(pane) {
		return nil, fmt.Errorf("history: invalid pane id %q", pane)
	}
	// One invocation, so that the counts and the rows are of one instant. The
	// counts tell an empty pane from one holding a single blank row, which
	// capture-pane prints the same.
	out, err := t.Run(ctx,
		"display-message", "-p", "-t", pane, captureFormat, ";",
		"capture-pane", "-p", "-e", "-J", "-t", pane, "-S", "-", "-E", captureEnd)
	if err != nil {
		return nil, err
	}
	head, rest, _ := strings.Cut(out, "\n")
	var cursorY, histSize int
	if _, err := fmt.Sscanf(head, "%d %d", &cursorY, &histSize); err != nil {
		return nil, fmt.Errorf("history: unexpected tmux reply %q", head)
	}
	if cursorY+histSize == 0 || maxBytes <= 0 {
		return nil, nil
	}
	// Run trimmed the newline that ended the last row.
	return normalize([]byte(rest+"\n"), maxBytes), nil
}

// Replay writes captured bytes to w, a terminal, so that they end up in its scrollback, and leaves the terminal with
// default attributes and the cursor at the start of a fresh line.
func Replay(w io.Writer, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	var b bytes.Buffer
	b.Grow(len(data) + 16)
	b.WriteString(sgrReset)
	b.Write(data)
	if data[len(data)-1] != '\n' {
		// The tty's ONLCR makes this a carriage return as well.
		b.WriteByte('\n')
	}
	b.WriteString(sgrReset)
	b.WriteString(linkClose)
	_, err := w.Write(b.Bytes())
	return err
}

// normalize turns the output of `capture-pane -e -J` into lines that each
// stand alone, drops blank cells at the ends of lines, and keeps the newest
// lines that fit in maxBytes. Every line ends with "\n".
//
// Why: with -e tmux prints only changes, so the colours of a row depend on the
// rows before it, and cutting the oldest lines off would change the look of
// the ones kept. Each line therefore begins by setting the state it needs and
// ends with it cleared. And -J keeps the blanks a program wrote to the end of
// a line (zsh writes a row of spaces before each prompt); replayed into a
// narrower pane they would wrap into blank rows.
func normalize(capture []byte, maxBytes int) []byte {
	text := strings.TrimSuffix(string(capture), "\n")
	var st state
	lines := make([]string, 0, strings.Count(text, "\n")+1)
	for _, raw := range strings.Split(text, "\n") {
		lines = append(lines, st.line(raw))
	}
	size, first := 0, len(lines)
	for first > 0 && size+len(lines[first-1])+1 <= maxBytes {
		first--
		size += len(lines[first]) + 1
	}
	var b strings.Builder
	b.Grow(size)
	for _, l := range lines[first:] {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// state is the terminal state a captured line starts from: the attributes in
// force and the open hyperlink.
type state struct {
	attrs map[string]string
	link  string // the OSC 8 sequence that opened the link, "" when none
}

// visibleBlank reports whether a space drawn in this state can be seen.
func (s *state) visibleBlank() bool {
	if s.link != "" {
		return true
	}
	for _, k := range []string{"bg", "r", "u", "s", "o"} {
		if _, ok := s.attrs[k]; ok {
			return true
		}
	}
	return false
}

// prefix is what recreates the state on a terminal that is at the defaults.
func (s *state) prefix() string {
	var b strings.Builder
	if len(s.attrs) > 0 {
		keys := make([]string, 0, len(s.attrs))
		for k := range s.attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("\x1b[0")
		for _, k := range keys {
			b.WriteByte(';')
			b.WriteString(s.attrs[k])
		}
		b.WriteByte('m')
	}
	b.WriteString(s.link)
	return b.String()
}

// line processes one captured line, starting from the state in s and leaving
// s as it is after the line. The result starts in, and ends in, the terminal's
// defaults.
func (s *state) line(raw string) string {
	raw = fixOverline(raw)
	prefix := s.prefix()
	keep := 0                      // end of the last cell that is not a trailing blank
	keepPlain := len(s.attrs) == 0 // whether no attribute is set at keep
	keepLink := s.link != ""
	for i := 0; i < len(raw); {
		switch {
		case raw[i] == 0x1b && i+1 < len(raw) && raw[i+1] == '[':
			j := i + 2
			for j < len(raw) && (raw[j] < 0x40 || raw[j] > 0x7e) {
				j++
			}
			if j < len(raw) && raw[j] == 'm' {
				s.apply(raw[i+2 : j])
			}
			i = min(j+1, len(raw))
		case raw[i] == 0x1b && i+1 < len(raw) && raw[i+1] == ']':
			j := i + 2
			for j < len(raw) && raw[j] != 0x07 && (raw[j] != 0x1b || j+1 >= len(raw) || raw[j+1] != '\\') {
				j++
			}
			end := j + 1
			if j < len(raw) && raw[j] == 0x1b {
				end++
			}
			end = min(end, len(raw))
			if rest, ok := strings.CutPrefix(raw[i+2:min(j, len(raw))], "8;"); ok {
				if _, url, _ := strings.Cut(rest, ";"); url != "" {
					s.link = raw[i:end]
				} else {
					s.link = ""
				}
			}
			i = end
		case raw[i] == 0x1b:
			i = min(i+2, len(raw))
		default:
			_, n := utf8.DecodeRuneInString(raw[i:])
			isBlank := raw[i] == ' ' && !s.visibleBlank()
			i += n
			if !isBlank {
				keep, keepPlain, keepLink = i, len(s.attrs) == 0, s.link != ""
			}
		}
	}
	out := prefix + raw[:keep]
	if !keepPlain {
		out += sgrReset
	}
	if keepLink {
		out += linkClose
	}
	return out
}

// fixOverline rewrites the parameter 5:3, which is how tmux prints overline
// (53) and which terminals read as blink, to 53 in the SGR sequences of raw.
// Only a whole parameter is rewritten: 38:5:3 and text are left alone.
func fixOverline(raw string) string {
	if !strings.Contains(raw, "5:3") {
		return raw
	}
	var b strings.Builder
	for i := 0; i < len(raw); {
		if raw[i] != 0x1b || i+1 >= len(raw) || raw[i+1] != '[' {
			b.WriteByte(raw[i])
			i++
			continue
		}
		j := i + 2
		for j < len(raw) && (raw[j] < 0x40 || raw[j] > 0x7e) {
			j++
		}
		if j >= len(raw) || raw[j] != 'm' {
			end := min(j+1, len(raw))
			b.WriteString(raw[i:end])
			i = end
			continue
		}
		parts := strings.Split(raw[i+2:j], ";")
		for k, p := range parts {
			if p == "5:3" {
				parts[k] = "53"
			}
		}
		b.WriteString("\x1b[")
		b.WriteString(strings.Join(parts, ";"))
		b.WriteByte('m')
		i = j + 1
	}
	return b.String()
}

// apply updates the attributes with the parameters of one SGR sequence.
func (s *state) apply(params string) {
	if s.attrs == nil {
		s.attrs = map[string]string{}
	}
	if params == "" {
		params = "0"
	}
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		head, sub, hasSub := strings.Cut(p, ":")
		n, err := strconv.Atoi(head)
		if err != nil {
			continue
		}
		switch {
		case n == 0 && !hasSub:
			clear(s.attrs)
		case n == 38 || n == 48 || n == 58:
			key := map[int]string{38: "fg", 48: "bg", 58: "ul"}[n]
			val := p
			if !hasSub && i+1 < len(parts) { // 38;5;n or 38;2;r;g;b
				take := 2
				if parts[i+1] == "2" {
					take = 4
				}
				end := min(i+1+take, len(parts))
				val = strings.Join(parts[i:end], ";")
				i = end - 1
			}
			s.attrs[key] = val
		case n == 39:
			delete(s.attrs, "fg")
		case n == 49:
			delete(s.attrs, "bg")
		case n == 59:
			delete(s.attrs, "ul")
		case n >= 30 && n <= 37, n >= 90 && n <= 97:
			s.attrs["fg"] = p
		case n >= 40 && n <= 47, n >= 100 && n <= 107:
			s.attrs["bg"] = p
		case n == 4 && hasSub && sub == "0":
			delete(s.attrs, "u")
		case n == 4 || n == 21:
			s.attrs["u"] = p
		case n == 5 && hasSub && sub == "3":
			// tmux prints overline (53) as 5:3, which terminals read as blink.
			s.attrs["o"] = "53"
		case n == 1:
			s.attrs["b"] = p
		case n == 2:
			s.attrs["d"] = p
		case n == 3:
			s.attrs["i"] = p
		case n == 5 || n == 6:
			s.attrs["k"] = p
		case n == 7:
			s.attrs["r"] = p
		case n == 8:
			s.attrs["h"] = p
		case n == 9:
			s.attrs["s"] = p
		case n == 53:
			s.attrs["o"] = p
		case n == 22:
			delete(s.attrs, "b")
			delete(s.attrs, "d")
		case n == 23:
			delete(s.attrs, "i")
		case n == 24:
			delete(s.attrs, "u")
		case n == 25:
			delete(s.attrs, "k")
		case n == 27:
			delete(s.attrs, "r")
		case n == 28:
			delete(s.attrs, "h")
		case n == 29:
			delete(s.attrs, "s")
		case n == 55:
			delete(s.attrs, "o")
		}
	}
}
