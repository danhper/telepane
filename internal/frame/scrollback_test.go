package frame

import (
	"fmt"
	"strings"
	"testing"
)

func rowsOf(prefix string, from, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = fmt.Appendf(nil, "%s-%d", prefix, from+i)
	}
	return out
}

func stateOf(cols int, lines [][]byte) *State {
	s := blank(cols, len(lines))
	copy(s.Lines, lines)
	return s
}

// When the pane only scrolled, the rows it lost are the ones the terminal
// already shows at the top: they must be scrolled out, not painted again, and
// the rows that moved up must not be painted either.
func TestScrollWritesOnlyTheNewRows(t *testing.T) {
	p, rec := newTestPainter(40, 8)
	p.SetAlt(false)
	rows := rowsOf("row", 0, 30)
	if err := p.Paint(stateOf(40, rows[0:8])); err != nil {
		t.Fatal(err)
	}
	rec.reset()

	p.Scrollback(rows[0:3], false)
	if err := p.Paint(stateOf(40, rows[3:11])); err != nil {
		t.Fatal(err)
	}
	out := rec.all()
	if len(rec.writes) != 1 {
		t.Fatalf("%d writes for one paint", len(rec.writes))
	}
	if n := strings.Count(out, "\n"); n != 3 {
		t.Fatalf("%d line feeds, want 3: %q", n, out)
	}
	for i := 0; i <= 7; i++ {
		if strings.Contains(out, fmt.Sprintf("row-%d\x1b", i)) {
			t.Fatalf("row-%d was painted again although the terminal already shows it: %q", i, out)
		}
	}
	for i := 8; i <= 10; i++ {
		if !strings.Contains(out, fmt.Sprintf("row-%d\x1b", i)) {
			t.Fatalf("the new row-%d was not painted: %q", i, out)
		}
	}
	if !strings.HasPrefix(out, syncOn) || !strings.HasSuffix(out, syncOff) {
		t.Fatalf("the update is not one synchronized write: %q", out)
	}

	// More rows than the screen has: the ones never shown are painted, a
	// screen at a time, and scrolled out.
	rec.reset()
	p.Scrollback(rows[3:25], false)
	if err := p.Paint(stateOf(40, rows[22:30])); err != nil {
		t.Fatal(err)
	}
	out = rec.all()
	if n := strings.Count(out, "\n"); n != 22 {
		t.Fatalf("%d line feeds, want 22", n)
	}
	for i := 11; i < 25; i++ {
		if strings.Count(out, fmt.Sprintf("row-%d\x1b", i)) < 1 {
			t.Fatalf("row-%d never reached the terminal: %q", i, out)
		}
	}
}

func TestScrollbackRowsCannotBreakTheScreen(t *testing.T) {
	p, rec := newTestPainter(40, 4)
	p.ClearSaves(true)
	p.SetAlt(false)
	// A line break in a row would scroll the terminal once more than counted.
	p.Scrollback([][]byte{[]byte("a\r\nb\n\nc")}, false)
	if err := p.Paint(blank(40, 4)); err != nil {
		t.Fatal(err)
	}
	out := rec.all()
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("%d line feeds for one history row: %q", n, out)
	}
	if !strings.Contains(out, "abc") {
		t.Fatalf("the row's text is gone: %q", out)
	}
}

func TestScrollbackNeedsNoRows(t *testing.T) {
	// A terminal without rows cannot scroll anything.
	rec := &recorder{}
	p := NewPainter(rec, 0, 0)
	_ = p.Start()
	p.SetAlt(false)
	p.Scrollback(rowsOf("r", 0, 5), true)
	if err := p.Paint(blank(0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestStopDropsQueuedScrollback(t *testing.T) {
	p, rec := newTestPainter(40, 4)
	p.Scrollback(rowsOf("queued", 0, 2), false)
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.all(), "queued") {
		t.Fatalf("Stop painted queued rows: %q", rec.all())
	}
}
