package frame_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// These tests paint on the main screen of a tmux pane and check what ends up
// in that pane's history: tmux is the judge of what a terminal keeps as
// scrollback.

func historySize(s *tmuxtest.Server, pane string) int {
	n, _ := strconv.Atoi(s.Display(pane, "#{history_size}"))
	return n
}

// historyRows returns the history rows of pane from index from on, counted
// from the oldest, each captured on its own.
func historyRows(s *tmuxtest.Server, pane string, from int) [][]byte {
	size := historySize(s, pane)
	var out [][]byte
	for i := from; i < size; i++ {
		y := strconv.Itoa(i - size)
		out = append(out, []byte(s.Run("capture-pane", "-p", "-e", "-N", "-t", pane, "-S", y, "-E", y)))
	}
	return out
}

// historyText returns the history of pane as rows of text.
func historyText(s *tmuxtest.Server, pane string) []string {
	size := historySize(s, pane)
	if size == 0 {
		return nil
	}
	out := s.Run("capture-pane", "-p", "-t", pane, "-S", "-", "-E", "-1")
	rows := strings.Split(out, "\n")
	for i := range rows {
		rows[i] = strings.TrimRight(rows[i], " ")
	}
	return rows[:min(len(rows), size)]
}

func expectHistory(t *testing.T, s *tmuxtest.Server, pane string, want []string) {
	t.Helper()
	var got []string
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("history of %s:\n%s\nwant:\n%s", pane, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
	tmuxtest.Eventually(t, "the history of "+pane, func() bool {
		got = historyText(s, pane)
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	})
}

func TestOracleScrollbackFollowsAScrollingPane(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	a := newSink(t, s, "remote", 80, 24)
	b := newSink(t, s, "local", 80, 24)
	p := frame.NewPainter(b, 80, 24)
	p.ClearSaves(true)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	p.SetAlt(false)

	line := 0
	lines := func(n int) string {
		var sb strings.Builder
		sb.WriteString("\x1b[24;1H")
		for range n {
			line++
			fmt.Fprintf(&sb, "\x1b[3%dmline %d\x1b[0m \x1b[1;4mstyled\x1b[0m\r\n", line%8, line)
		}
		return sb.String()
	}
	sent := 0
	// A few rows, less than a screen, more than a screen, and a change of a
	// row that stays on screen together with a scroll.
	steps := []string{
		lines(5), lines(3), lines(20), lines(1), lines(70),
		lines(2) + "\x1b[3;1H\x1b[2Kchanged in place", lines(30),
	}
	for i, data := range steps {
		a.feed(t, s, i, data)
		st := capture(t, s, a.pane)
		rows := historyRows(s, a.pane, sent)
		sent += len(rows)
		p.Scrollback(rows, false)
		if err := p.Paint(st); err != nil {
			t.Fatal(err)
		}
		expectRows(t, s, b.pane, s.CaptureRows(a.pane))
		expectHistory(t, s, b.pane, historyText(s, a.pane))
		expectCursor(t, s, b.pane, st.Cursor.X, st.Cursor.Y)
	}
	if got := s.Display(b.pane, "#{alternate_on}"); got != "0" {
		t.Fatalf("alternate_on = %s, want the main screen", got)
	}
	// The history keeps attributes, as the remote's does.
	want := tmuxtest.NormalizeRows(toStrings(historyRows(s, a.pane, sent-10)))
	got := tmuxtest.NormalizeRows(toStrings(historyRows(s, b.pane, sent-10)))
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("history row %d:\n got %q\nwant %q", i, got[i], want[i])
		}
	}
}

func toStrings(rows [][]byte) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = string(r)
	}
	return out
}

func numbered(prefix string, from, n int) (rows [][]byte, text []string) {
	for i := from; i < from+n; i++ {
		text = append(text, fmt.Sprintf("%s %d", prefix, i))
		rows = append(rows, []byte(text[len(text)-1]))
	}
	return rows, text
}

func screenOf(cols, rows int, prefix string) *frame.State {
	st := &frame.State{Cols: cols, Rows: rows, Lines: make([][]byte, rows)}
	for y := range rows - 2 {
		st.Lines[y] = fmt.Appendf(nil, "%s row %d", prefix, y)
	}
	st.Cursor.Visible = true
	st.Cursor.Y = rows - 2
	return st
}

func expectState(t *testing.T, s *tmuxtest.Server, pane string, st *frame.State) {
	t.Helper()
	want := make([]string, len(st.Lines))
	for y, l := range st.Lines {
		want[y] = string(l)
	}
	expectRows(t, s, pane, want)
}

func TestOracleScrollbackBehindTheAlternateScreen(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	b := newSink(t, s, "local", 60, 12)
	p := frame.NewPainter(b, 60, 12)
	p.ClearSaves(true)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	// The remote program is full screen; its history from before arrives in
	// two batches, the second larger than the screen.
	full := screenOf(60, 12, "editor")
	rows, text := numbered("old", 1, 5)
	p.Scrollback(rows, true)
	if err := p.Paint(full); err != nil {
		t.Fatal(err)
	}
	expectHistory(t, s, b.pane, text)
	expectState(t, s, b.pane, full)
	more, moreText := numbered("old", 6, 30)
	p.Scrollback(more, false)
	if err := p.Paint(full); err != nil {
		t.Fatal(err)
	}
	text = append(text, moreText...)
	expectHistory(t, s, b.pane, text)
	expectState(t, s, b.pane, full)
	if got := s.Display(b.pane, "#{alternate_on}"); got != "1" {
		t.Fatalf("alternate_on = %s while the remote program is full screen", got)
	}

	// The program ends: the main screen is shown, repainted in full, and the
	// scrollback is untouched.
	shell := screenOf(60, 12, "shell")
	p.SetAlt(false)
	if err := p.Paint(shell); err != nil {
		t.Fatal(err)
	}
	expectState(t, s, b.pane, shell)
	expectHistory(t, s, b.pane, text)
	if got := s.Display(b.pane, "#{alternate_on}"); got != "0" {
		t.Fatalf("alternate_on = %s after the program left the alternate screen", got)
	}

	// And back, with rows arriving on the main screen in between.
	rows, moreText = numbered("new", 1, 3)
	p.Scrollback(rows, false)
	if err := p.Paint(shell); err != nil {
		t.Fatal(err)
	}
	text = append(text, moreText...)
	expectHistory(t, s, b.pane, text)
	expectState(t, s, b.pane, shell)
	p.SetAlt(true)
	if err := p.Paint(full); err != nil {
		t.Fatal(err)
	}
	expectState(t, s, b.pane, full)
	expectHistory(t, s, b.pane, text)
}

func TestOracleScrollbackClear(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	b := newSink(t, s, "local", 60, 12)
	p := frame.NewPainter(b, 60, 12)
	p.ClearSaves(true)
	_ = p.Start()
	p.SetAlt(false)
	st := screenOf(60, 12, "shell")
	rows, text := numbered("first", 1, 40)
	p.Scrollback(rows, false)
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	expectHistory(t, s, b.pane, text)

	// Rows queued before a clear are dropped with what the terminal holds.
	stale, _ := numbered("stale", 1, 4)
	p.Scrollback(stale, false)
	rows, text = numbered("second", 1, 7)
	p.Scrollback(rows, true)
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	expectHistory(t, s, b.pane, text)
	expectState(t, s, b.pane, st)

	p.Scrollback(nil, true)
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	expectHistory(t, s, b.pane, nil)
	expectState(t, s, b.pane, st)
}

func TestOracleMainScreenKeepsWhatWasThere(t *testing.T) {
	t.Parallel()
	for _, clearSaves := range []bool{true, false} {
		t.Run(fmt.Sprintf("clearSaves=%v", clearSaves), func(t *testing.T) {
			t.Parallel()
			s := newServer(t)
			b := newSink(t, s, "local", 60, 12)
			if _, err := b.Write([]byte("$ make\r\nbuilt\r\n$ telepane attach\r\n")); err != nil {
				t.Fatal(err)
			}
			s.WaitForText(b.pane, "telepane attach")
			p := frame.NewPainter(b, 60, 12)
			p.ClearSaves(clearSaves)
			_ = p.Start()
			p.SetAlt(false)
			st := screenOf(60, 12, "shell")
			rows, text := numbered("remote", 1, 3)
			p.Scrollback(rows, false)
			if err := p.Paint(st); err != nil {
				t.Fatal(err)
			}
			expectState(t, s, b.pane, st)
			want := []string{"$ make", "built", "$ telepane attach"}
			if !clearSaves {
				// The whole screen was scrolled away, blank rows included.
				want = append(want, make([]string, 9)...)
			}
			expectHistory(t, s, b.pane, append(want, text...))
		})
	}
}

func TestOracleStopOnTheMainScreen(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	b := newSink(t, s, "local", 60, 12)
	p := frame.NewPainter(b, 60, 12)
	p.ClearSaves(true)
	_ = p.Start()
	p.SetAlt(false)
	st := &frame.State{Cols: 60, Rows: 12, Lines: make([][]byte, 12)}
	st.Lines[0], st.Lines[1], st.Lines[2] = []byte("$ ls"), []byte("a b c"), []byte("$ exit")
	st.Cursor.Visible = true
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	expectState(t, s, b.pane, st)
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	// What is printed next goes right below what the pane showed last.
	expectCursor(t, s, b.pane, 0, 3)
	expectState(t, s, b.pane, st)

	// A full screen is moved up by one row to make room.
	b2 := newSink(t, s, "local2", 60, 12)
	p2 := frame.NewPainter(b2, 60, 12)
	p2.ClearSaves(true)
	_ = p2.Start()
	p2.SetAlt(false)
	fullSt := &frame.State{Cols: 60, Rows: 12, Lines: make([][]byte, 12)}
	for y := range fullSt.Lines {
		fullSt.Lines[y] = fmt.Appendf(nil, "row %d", y)
	}
	if err := p2.Paint(fullSt); err != nil {
		t.Fatal(err)
	}
	if err := p2.Stop(); err != nil {
		t.Fatal(err)
	}
	expectCursor(t, s, b2.pane, 0, 11)
	expectHistory(t, s, b2.pane, []string{"row 0"})
}

func TestOracleScrollbackUnderANotice(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	b := newSink(t, s, "local", 60, 12)
	p := frame.NewPainter(b, 60, 12)
	p.ClearSaves(true)
	_ = p.Start()
	p.SetAlt(false)
	st := screenOf(60, 12, "shell")
	if err := p.Paint(st); err != nil {
		t.Fatal(err)
	}
	if err := p.Notice("reconnecting"); err != nil {
		t.Fatal(err)
	}
	s.WaitForText(b.pane, "reconnecting")

	// The pane scrolled by two rows: its old top rows are the new history.
	// The notice covers part of the first and must not go with it.
	next := &frame.State{Cols: 60, Rows: 12, Lines: make([][]byte, 12)}
	copy(next.Lines, st.Lines[2:])
	next.Lines[8], next.Lines[9] = []byte("fresh one"), []byte("fresh two")
	next.Cursor = st.Cursor
	p.Scrollback(st.Lines[:2], false)
	if err := p.Paint(next); err != nil {
		t.Fatal(err)
	}
	expectHistory(t, s, b.pane, []string{"shell row 0", "shell row 1"})
	s.WaitForText(b.pane, "reconnecting")
	if err := p.Notice(""); err != nil {
		t.Fatal(err)
	}
	expectState(t, s, b.pane, next)
}
