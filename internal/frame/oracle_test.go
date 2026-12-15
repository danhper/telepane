package frame_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// sink is a tmux pane that acts as a raw terminal: it runs cat on a named
// pipe with the tty in raw mode, so bytes written to the pipe reach tmux's
// terminal parser untouched and unmodified (no echo, no output processing).
type sink struct {
	pane string
	w    *os.File
}

func newSink(t *testing.T, s *tmuxtest.Server, name string, cols, rows int) *sink {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), name)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	pane := s.NewSession(name, cols, rows, fmt.Sprintf("stty raw -echo; exec cat '%s'", fifo))
	// Opening for write blocks until cat has opened the read end.
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return &sink{pane: pane, w: w}
}

func (k *sink) Write(p []byte) (int, error) { return k.w.Write(p) }

// feed writes terminal output to the sink and waits until tmux has processed
// it: the output ends by moving the cursor to a position unique to this step,
// and bytes are parsed in order, so everything before it has been applied.
func (k *sink) feed(t *testing.T, s *tmuxtest.Server, step int, data string) {
	t.Helper()
	x, y := 70+step%9, 20+step%3
	data += fmt.Sprintf("\x1b[%d;%dH", y+1, x+1)
	if _, err := k.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%d %d", x, y)
	s.Eventually("sink to process its input", func() bool {
		return s.Display(k.pane, "#{cursor_x} #{cursor_y}") == want
	})
}

func capture(t *testing.T, s *tmuxtest.Server, pane string) *frame.State {
	t.Helper()
	rows := s.CaptureRows(pane)
	st := &frame.State{Rows: len(rows), Lines: make([][]byte, len(rows))}
	st.Cols, _ = strconv.Atoi(s.Display(pane, "#{pane_width}"))
	for y, r := range rows {
		st.Lines[y] = []byte(r)
	}
	var vis int
	_, _ = fmt.Sscanf(s.Display(pane, "#{cursor_x} #{cursor_y} #{cursor_flag}"), "%d %d %d",
		&st.Cursor.X, &st.Cursor.Y, &vis)
	st.Cursor.Visible = vis == 1
	return st
}

// sgrState tracks which attributes are active while walking a captured row.
type sgrState struct {
	attrs map[string]string
	link  bool
}

func (g *sgrState) isDefault() bool { return len(g.attrs) == 0 && !g.link }

func (g *sgrState) apply(params string) {
	if params == "" {
		params = "0"
	}
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		head, _, hasSub := strings.Cut(p, ":")
		n, _ := strconv.Atoi(head)
		switch {
		case n == 0 && !hasSub:
			g.attrs = map[string]string{}
		case n == 38 || n == 48 || n == 58:
			key := map[int]string{38: "fg", 48: "bg", 58: "ul"}[n]
			val := p
			if !hasSub && i+1 < len(parts) { // semicolon form: 38;5;n or 38;2;r;g;b
				take := 2
				if parts[i+1] == "2" {
					take = 4
				}
				end := min(i+1+take, len(parts))
				val = strings.Join(parts[i:end], ";")
				i = end - 1
			}
			g.attrs[key] = val
		case n == 39:
			delete(g.attrs, "fg")
		case n == 49:
			delete(g.attrs, "bg")
		case n == 59:
			delete(g.attrs, "ul")
		case n >= 30 && n <= 37, n >= 90 && n <= 97:
			g.attrs["fg"] = p
		case n >= 40 && n <= 47, n >= 100 && n <= 107:
			g.attrs["bg"] = p
		case n == 4 || n == 21:
			g.attrs["underline"] = p
		case n == 24:
			delete(g.attrs, "underline")
		case n == 22:
			delete(g.attrs, "bold")
			delete(g.attrs, "dim")
		case n >= 23 && n <= 29:
			delete(g.attrs, map[int]string{23: "italic", 25: "blink", 27: "reverse", 28: "hidden", 29: "strike"}[n])
		case n == 55:
			delete(g.attrs, "overline")
		default:
			g.attrs[strconv.Itoa(n)] = p
		}
	}
}

// normalize drops everything after the last cell that is visibly different
// from an untouched cell: a space drawn with default attributes outside a
// hyperlink, together with any escape sequences that follow it.
//
// Why this is the right equivalence: the painter clears each row to the end
// of line before writing it, so cells past the row bytes are blank defaults,
// while tmux's capture of the source pane may or may not pad the same cells
// with spaces (it keeps spaces that were explicitly written, e.g. by a TAB
// expansion or an erase). Both render identically. Spaces with a background,
// reverse video, underline or inside a link are visible and are kept, as are
// all bytes before the last visible cell, so any real difference in styling,
// content or ordering is still caught.
func normalize(row string) string {
	g := &sgrState{attrs: map[string]string{}}
	keep := 0
	for i := 0; i < len(row); {
		c := row[i]
		switch {
		case c == 0x1b && i+1 < len(row) && row[i+1] == '[':
			j := i + 2
			for j < len(row) && (row[j] < 0x40 || row[j] > 0x7e) {
				j++
			}
			if j < len(row) && row[j] == 'm' {
				g.apply(row[i+2 : j])
			}
			i = j + 1
		case c == 0x1b && i+1 < len(row) && row[i+1] == ']':
			j := i + 2
			for j < len(row) && row[j] != 0x07 && (row[j] != 0x1b || j+1 >= len(row) || row[j+1] != '\\') {
				j++
			}
			body := row[i+2 : min(j, len(row))]
			if rest, ok := strings.CutPrefix(body, "8;"); ok {
				_, url, _ := strings.Cut(rest, ";")
				g.link = url != ""
			}
			if j < len(row) && row[j] == 0x1b {
				j++
			}
			i = j + 1
		case c == 0x1b:
			i += 2
		default:
			_, n := utf8.DecodeRuneInString(row[i:])
			i += n
			if c != ' ' || !g.isDefault() {
				keep = i
			}
		}
	}
	return row[:min(keep, len(row))]
}

func normalizeAll(rows []string) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = normalize(r)
	}
	return out
}

// expectRows polls until rows of pane equal want after normalisation. When it
// times out the last difference is logged.
func expectRows(t *testing.T, s *tmuxtest.Server, pane string, want []string) {
	t.Helper()
	want = normalizeAll(want)
	var diff string
	t.Cleanup(func() {
		if t.Failed() && diff != "" {
			t.Logf("last difference in pane %s:\n%s", pane, diff)
		}
	})
	tmuxtest.Eventually(t, "pane "+pane+" to show the painted rows", func() bool {
		got := normalizeAll(s.CaptureRows(pane))
		var sb strings.Builder
		if len(got) != len(want) {
			fmt.Fprintf(&sb, "got %d rows, want %d\n", len(got), len(want))
		}
		for i := range min(len(got), len(want)) {
			if got[i] != want[i] {
				fmt.Fprintf(&sb, "row %d:\n got %q\nwant %q\n", i, got[i], want[i])
			}
		}
		diff = sb.String()
		return diff == ""
	})
}

func expectCursor(t *testing.T, s *tmuxtest.Server, pane string, x, y int) {
	t.Helper()
	want := fmt.Sprintf("%d %d", x, y)
	tmuxtest.Eventually(t, "cursor of "+pane+" at "+want, func() bool {
		return s.Display(pane, "#{cursor_x} #{cursor_y}") == want
	})
}

func newServer(t *testing.T) *tmuxtest.Server {
	t.Helper()
	s := tmuxtest.Start(t)
	s.Run("set-option", "-s", "extended-keys", "on")
	return s
}

// varied is a script whose output exercises the attributes the painter has to
// carry through verbatim.
const varied = `
printf '\033[31mred\033[0m \033[1;32mbold green\033[0m \033[3mitalic\033[0m \033[4munderline\033[0m \033[2mdim\033[0m\n'
printf '\033[38;5;208morange256\033[0m \033[48;5;21m bg256 \033[0m \033[38;2;10;200;30mtruecolour\033[48;2;100;0;100m tcbg\033[0m\n'
printf '\033[4:3m\033[58;2;255;0;0mcurly red\033[0m \033[9mstrike\033[0m \033[7mreverse\033[0m\n'
printf '\033]8;;http://example.com/a\033\\link text\033]8;;\033\\ after link\n'
printf '\346\274\242\345\255\227 wide \360\237\230\200\360\237\221\215 emoji e\314\201 combining\n'
printf 'a\tb\tc\n'
printf 'before\033[44m\033[K\033[0m\n'
printf '\033[33m'; printf 'x%.0s' $(seq 1 80); printf '\033[0m\n'
printf '  leading spaces and trailing   \n'
printf 'DONE'
`

// newRemote starts a pane running script and returns its State once it is done.
func newRemote(t *testing.T, s *tmuxtest.Server, cols, rows int) (string, *frame.State) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "varied.sh")
	if err := os.WriteFile(path, []byte(varied+"\nsleep 600\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pane := s.NewSession("remote", cols, rows, "sh "+path)
	s.WaitForText(pane, "DONE")
	return pane, capture(t, s, pane)
}

func TestOracleVariedContent(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	a, state := newRemote(t, s, 80, 24)
	b := newSink(t, s, "local", 80, 24)
	p := frame.NewPainter(b, 80, 24)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	if err := p.Paint(state); err != nil {
		t.Fatal(err)
	}
	expectRows(t, s, b.pane, s.CaptureRows(a))
	expectCursor(t, s, b.pane, state.Cursor.X, state.Cursor.Y)
	if got := s.Display(b.pane, "#{cursor_flag}"); got != "1" {
		t.Fatalf("cursor_flag = %s", got)
	}
}

func TestOracleIncremental(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	a := newSink(t, s, "remote", 80, 24)
	b := newSink(t, s, "local", 80, 24)
	p := frame.NewPainter(b, 80, 24)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("0123456789", 7)
	steps := []string{
		// S1: colourful rows, a long row, another long row to be replaced.
		"\x1b[2J\x1b[H\x1b[31mred\x1b[0m line\r\n\x1b[1;4;38;2;1;2;3mstyled\x1b[0m\r\n" +
			"\x1b[5;1H" + long + "\r\n\x1b[7;1H\x1b[44m\x1b[Kbg row\x1b[0m\r\n\x1b[8;1H" + long + "\x1b[0m",
		// S2: scroll three rows, shrink the long row to a short one, replace the
		// other long row by one with a TAB.
		"\x1b[24;1H\r\n\r\n\r\n\x1b[2;1H\x1b[2Kshort\x1b[5;1H\x1b[2Ka\tb\x1b[0m",
		// S3: clear, then a little text and a hyperlink.
		"\x1b[2J\x1b[Hafter clear \x1b]8;;http://e.example\x1b\\link\x1b]8;;\x1b\\ \x1b[3 q",
	}
	for i, data := range steps {
		a.feed(t, s, i, data)
		st := capture(t, s, a.pane)
		if err := p.Paint(st); err != nil {
			t.Fatal(err)
		}
		expectRows(t, s, b.pane, s.CaptureRows(a.pane))
		expectCursor(t, s, b.pane, st.Cursor.X, st.Cursor.Y)
	}
}

func TestOracleModeMirroring(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	b := newSink(t, s, "local", 40, 10)
	const format = "#{pane_private_modes}|#{pane_key_mode}|#{keypad_flag}"
	initial := s.Display(b.pane, format)
	p := frame.NewPainter(b, 40, 10)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "local terminal to enter the alternate screen", func() bool {
		return s.Display(b.pane, "#{alternate_on}") == "1"
	})
	st := &frame.State{Cols: 40, Rows: 10, Lines: make([][]byte, 10)}
	st.Cursor.Visible = true
	st.Modes = wire.Modes{Private: []int{1, 1000, 1006, 2004}, KeyMode: 2, Keypad: true}
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	var got string
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("modes: initial %q, last seen %q", initial, got)
		}
	})
	tmuxtest.Eventually(t, "modes to be mirrored", func() bool {
		got = s.Display(b.pane, format)
		fields := strings.Split(got, "|")
		if len(fields) != 3 || fields[2] != "1" || fields[1] != "Ext 2" {
			return false
		}
		for _, m := range []string{"1", "1000", "1006", "2004"} {
			if !strings.Contains(" "+strings.NewReplacer(",", " ").Replace(fields[0])+" ", " "+m+" ") {
				return false
			}
		}
		return true
	})
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "modes to be reset and the alternate screen left", func() bool {
		return s.Display(b.pane, format) == initial && s.Display(b.pane, "#{alternate_on}") == "0"
	})
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestOracleRemoteLargerThanLocal(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	a := newSink(t, s, "remote", 100, 30)
	var data strings.Builder
	data.WriteString("\x1b[2J\x1b[H")
	for y := range 30 {
		fmt.Fprintf(&data, "\x1b[%d;1H\x1b[3%dmrow %02d\x1b[0m", y+1, y%8, y)
	}
	// One row wider than the local terminal, plain ASCII so the expected
	// clipped text is easy to state, and the cursor far down.
	data.WriteString("\x1b[27;1H\x1b[2K" + strings.Repeat("0123456789", 9))
	data.WriteString("\x1b[26;5H")
	a.feed(t, s, 0, data.String())
	// feed moved the cursor; put it on row 25.
	if _, err := a.Write([]byte("\x1b[26;5H")); err != nil {
		t.Fatal(err)
	}
	expectCursor(t, s, a.pane, 4, 25)
	st := capture(t, s, a.pane)

	b := newSink(t, s, "local", 60, 12)
	p := frame.NewPainter(b, 60, 12)
	_ = p.Start()
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	// offset = min(25-12+1, 30-12) = 14: remote rows 14..25.
	all := s.CaptureRows(a.pane)
	want := make([]string, 12)
	copy(want, all[14:26])
	expectRows(t, s, b.pane, want)
	expectCursor(t, s, b.pane, 4, 11)

	// The cursor moves to the top: the window scrolls back.
	if _, err := a.Write([]byte("\x1b[1;1H")); err != nil {
		t.Fatal(err)
	}
	expectCursor(t, s, a.pane, 0, 0)
	st = capture(t, s, a.pane)
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	copy(want, s.CaptureRows(a.pane)[:12])
	expectRows(t, s, b.pane, want)
	expectCursor(t, s, b.pane, 0, 0)

	// Too-wide row: clipped, the last column may be inexact. Show the wide row
	// by moving the cursor onto it.
	if _, err := a.Write([]byte("\x1b[27;1H")); err != nil {
		t.Fatal(err)
	}
	expectCursor(t, s, a.pane, 0, 26)
	if err := p.Paint(capture(t, s, a.pane)); err != nil {
		t.Fatal(err)
	}
	// offset = min(26-12+1, 18) = 15: row 26 is local row 11.
	wantText := strings.Repeat("0123456789", 5) + "012345678"
	tmuxtest.Eventually(t, "wide row to be clipped", func() bool {
		got := s.Run("capture-pane", "-p", "-t", b.pane, "-S", "11", "-E", "11")
		return strings.HasPrefix(got, wantText)
	})
}

func TestOracleRemoteSmallerThanLocal(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	a, st := newRemote(t, s, 40, 10)
	b := newSink(t, s, "local", 80, 24)
	p := frame.NewPainter(b, 80, 24)
	_ = p.Start()
	// Leave junk below the remote content; painting must clear it.
	junk := &frame.State{Cols: 80, Rows: 24, Lines: make([][]byte, 24)}
	for y := range junk.Lines {
		junk.Lines[y] = []byte("junk junk junk")
	}
	if err := p.Paint(junk); err != nil {
		t.Fatal(err)
	}
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	want := make([]string, 24)
	copy(want, s.CaptureRows(a))
	expectRows(t, s, b.pane, want)
	expectCursor(t, s, b.pane, st.Cursor.X, st.Cursor.Y)
}
