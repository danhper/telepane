package frame

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/wire"
)

func blank(cols, rows int) *State {
	s := &State{Cols: cols, Rows: rows, Lines: make([][]byte, rows)}
	s.Cursor.Visible = true
	return s
}

func newTestPainter(cols, rows int) (*Painter, *recorder) {
	rec := &recorder{}
	p := NewPainter(rec, cols, rows)
	if err := p.Start(); err != nil {
		panic(err)
	}
	rec.reset()
	return p, rec
}

func TestEachCallIsOneWrite(t *testing.T) {
	rec := &recorder{}
	p := NewPainter(rec, 20, 5)
	r := rand.New(rand.NewPCG(7, 8))
	check := func(what string, err error, max int) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if len(rec.writes) > max {
			t.Fatalf("%s: %d writes", what, len(rec.writes))
		}
		rec.reset()
	}
	check("Start", p.Start(), 1)
	for range 50 {
		check("Paint", p.Paint(randState(r, 20, 5)), 1)
	}
	check("Notice", p.Notice("reconnecting"), 1)
	check("Paint+notice", p.Paint(randState(r, 20, 5)), 1)
	check("Notice off", p.Notice(""), 1)
	check("Stop", p.Stop(), 1)
}

func TestUnchangedWritesNothing(t *testing.T) {
	p, rec := newTestPainter(20, 5)
	s := blank(20, 5)
	s.Lines[1] = []byte("abc")
	s.Modes = wire.Modes{Private: []int{1, 1000}, KeyMode: 2, Keypad: true}
	s.Title = "t"
	if err := p.Paint(s); err != nil || len(rec.writes) != 1 {
		t.Fatalf("first paint: %v, %d writes", err, len(rec.writes))
	}
	rec.reset()
	if err := p.Paint(s.Clone()); err != nil || len(rec.writes) != 0 {
		t.Fatalf("repeat paint wrote %q", rec.all())
	}
	p.Invalidate()
	if err := p.Paint(s); err != nil || len(rec.writes) != 1 {
		t.Fatal("Invalidate must force a repaint")
	}
	rec.reset()
	p.Resize(20, 5)
	if err := p.Paint(s); err != nil || len(rec.writes) != 1 {
		t.Fatal("Resize must force a repaint")
	}
	if n := strings.Count(rec.all(), "\x1b[2K"); n != 5 {
		t.Fatalf("repaint addressed %d rows, want 5", n)
	}
}

func TestOnlyChangedRowsAddressed(t *testing.T) {
	p, rec := newTestPainter(20, 6)
	s := blank(20, 6)
	for y := range s.Lines {
		s.Lines[y] = []byte{byte('a' + y)}
	}
	_ = p.Paint(s)
	rec.reset()
	s2 := s.Clone()
	s2.Lines[4] = []byte("new")
	_ = p.Paint(s2)
	out := rec.all()
	if n := strings.Count(out, "\x1b[2K"); n != 1 {
		t.Fatalf("%d rows written: %q", n, out)
	}
	want := "\x1b[5;1H\x1b[0m\x1b[2Knew\x1b[0m\x1b]8;;\x1b\\"
	if !strings.Contains(out, want) {
		t.Fatalf("output %q lacks %q", out, want)
	}
	if !strings.HasPrefix(out, "\x1b[?2026h") || !strings.HasSuffix(out, "\x1b[?2026l") {
		t.Fatalf("not in a synchronized update: %q", out)
	}
}

func TestModeTransitions(t *testing.T) {
	p, rec := newTestPainter(20, 3)
	s := blank(20, 3)
	s.Modes = wire.Modes{Private: []int{1, 1000, 2004, 9999, 25, 7}, KeyMode: 1, Keypad: true}
	_ = p.Paint(s)
	out := rec.all()
	for _, want := range []string{"\x1b[?1h", "\x1b[?1000h", "\x1b[?2004h", "\x1b[>4;1m", "\x1b="} {
		if strings.Count(out, want) != 1 {
			t.Errorf("want %q once in %q", want, out)
		}
	}
	for _, bad := range []string{"9999", "?7h", "?7l", "?25h\x1b[?25h"} {
		if strings.Contains(out, bad) {
			t.Errorf("unexpected %q in %q", bad, out)
		}
	}
	rec.reset()
	s2 := s.Clone()
	s2.Modes = wire.Modes{Private: []int{1, 1006}, KeyMode: 0, Keypad: false}
	_ = p.Paint(s2)
	out = rec.all()
	for _, want := range []string{"\x1b[?1000l", "\x1b[?2004l", "\x1b[?1006h", "\x1b[>4;0m", "\x1b>"} {
		if strings.Count(out, want) != 1 {
			t.Errorf("want %q once in %q", want, out)
		}
	}
	if strings.Contains(out, "\x1b[?1h") || strings.Contains(out, "\x1b[?1l") {
		t.Errorf("mode 1 did not change but was written: %q", out)
	}
	if strings.Contains(out, "\x1b[2K") {
		t.Errorf("mode change repainted rows: %q", out)
	}
}

func TestStopUndoesEverything(t *testing.T) {
	p, rec := newTestPainter(20, 3)
	s := blank(20, 3)
	s.Modes = wire.Modes{Private: []int{1, 1000, 1006, 2004}, KeyMode: 2, Keypad: true}
	s.Cursor.Shape, s.Cursor.Blink = wire.CursorBar, false
	_ = p.Paint(s)
	rec.reset()
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	out := rec.all()
	for _, want := range []string{"\x1b[?1l", "\x1b[?1000l", "\x1b[?1006l", "\x1b[?2004l",
		"\x1b[>4;0m", "\x1b>", "\x1b[0 q", "\x1b[?25h", "\x1b[?7h", "\x1b[?1049l", "\x1b[0m", "\x1b]8;;\x1b\\"} {
		if strings.Count(out, want) != 1 {
			t.Errorf("want %q once in %q", want, out)
		}
	}
	if !strings.HasSuffix(out, "\x1b[?1049l") {
		t.Errorf("must end by leaving the alternate screen: %q", out)
	}
	rec.reset()
	if err := p.Stop(); err != nil || len(rec.writes) != 0 {
		t.Fatalf("second Stop wrote %q", rec.all())
	}
}

func TestStopWithoutPaint(t *testing.T) {
	rec := &recorder{}
	p := NewPainter(rec, 10, 3)
	_ = p.Stop()
	if len(rec.writes) != 0 {
		t.Fatal("Stop before Start wrote")
	}
	_ = p.Start()
	rec.reset()
	_ = p.Stop()
	out := rec.all()
	if len(rec.writes) != 1 || !strings.Contains(out, "\x1b[?7h") || !strings.Contains(out, "\x1b[?1049l") {
		t.Fatalf("Stop = %q", out)
	}
	if strings.Contains(out, " q") || strings.Contains(out, "\x1b[?1l") {
		t.Fatalf("Stop reset things that were never set: %q", out)
	}
}

func TestCropOffset(t *testing.T) {
	for _, c := range []struct{ cy, remote, local, want int }{
		{0, 30, 10, 0}, {9, 30, 10, 0}, {10, 30, 10, 1}, {29, 30, 10, 20},
		{50, 30, 10, 20}, {5, 5, 10, 0}, {4, 5, 5, 0}, {-3, 30, 10, 0},
	} {
		if got := cropOffset(c.cy, c.remote, c.local); got != c.want {
			t.Errorf("cropOffset(%d,%d,%d) = %d, want %d", c.cy, c.remote, c.local, got, c.want)
		}
	}
}

func TestCropPaintsCursorRow(t *testing.T) {
	p, rec := newTestPainter(30, 4)
	s := blank(30, 10)
	for y := range s.Lines {
		s.Lines[y] = []byte{byte('0' + y)}
	}
	s.Cursor = wire.Cursor{X: 3, Y: 8, Visible: true}
	_ = p.Paint(s)
	out := rec.all()
	// offset = min(8-4+1, 10-4) = 5: remote rows 5..8 on local rows 1..4.
	for y, want := range []string{"5", "6", "7", "8"} {
		seq := "\x1b[" + string(rune('1'+y)) + ";1H\x1b[0m\x1b[2K" + want + "\x1b[0m"
		if !strings.Contains(out, seq) {
			t.Errorf("row %d: %q missing from %q", y, seq, out)
		}
	}
	if !strings.Contains(out, "\x1b[4;4H") || !strings.HasSuffix(out, "\x1b[?25h\x1b[?2026l") {
		t.Errorf("cursor not at 4;4 and visible: %q", out)
	}
	// Cursor above the window after a state change: hidden.
	rec.reset()
	s2 := s.Clone()
	s2.Cursor.Y = 9
	s2.Cursor.X = 40
	_ = p.Paint(s2)
	if !strings.Contains(rec.all(), "\x1b[?25l") {
		t.Errorf("cursor outside the visible columns must be hidden: %q", rec.all())
	}
}

func TestSmallRemoteClearsRest(t *testing.T) {
	p, rec := newTestPainter(20, 6)
	s := blank(10, 2)
	s.Lines = [][]byte{[]byte("a"), []byte("b")}
	_ = p.Paint(s)
	// Rows 0 and 1 hold text; the others were blank already.
	if n := strings.Count(rec.all(), "\x1b[2K"); n != 2 {
		t.Fatalf("%d rows written", n)
	}
	rec.reset()
	s2 := blank(10, 1)
	s2.Lines = [][]byte{[]byte("a")}
	_ = p.Paint(s2)
	if !strings.Contains(rec.all(), "\x1b[2;1H\x1b[0m\x1b[2K") {
		t.Fatalf("row 2 not cleared: %q", rec.all())
	}
}

func TestCursorShapeOnlyOnChange(t *testing.T) {
	p, rec := newTestPainter(20, 3)
	s := blank(20, 3)
	_ = p.Paint(s)
	if strings.Contains(rec.all(), " q") {
		t.Fatalf("default shape needs no sequence: %q", rec.all())
	}
	for _, c := range []struct {
		shape int
		blink bool
		want  string
	}{
		{wire.CursorBlock, true, "\x1b[1 q"}, {wire.CursorBlock, false, "\x1b[2 q"},
		{wire.CursorUnderline, true, "\x1b[3 q"}, {wire.CursorUnderline, false, "\x1b[4 q"},
		{wire.CursorBar, true, "\x1b[5 q"}, {wire.CursorBar, false, "\x1b[6 q"},
	} {
		rec.reset()
		s.Cursor.Shape, s.Cursor.Blink = c.shape, c.blink
		_ = p.Paint(s)
		if !strings.Contains(rec.all(), c.want) {
			t.Errorf("shape %d blink %v: want %q in %q", c.shape, c.blink, c.want, rec.all())
		}
		rec.reset()
		s.Cursor.X++
		_ = p.Paint(s)
		if strings.Contains(rec.all(), " q") {
			t.Errorf("shape re-sent on a cursor move: %q", rec.all())
		}
	}
}

func TestTitle(t *testing.T) {
	p, rec := newTestPainter(20, 3)
	s := blank(20, 3)
	s.Title = "a\x1bb\x07c"
	_ = p.Paint(s)
	out := rec.all()
	if !strings.Contains(out, "\x1b[22;2t\x1b]2;abc\x1b\\") {
		t.Fatalf("title not pushed and set: %q", out)
	}
	rec.reset()
	_ = p.Paint(s)
	if len(rec.writes) != 0 {
		t.Fatal("unchanged title rewritten")
	}
	// Changing title again does not push a second time.
	s2 := s.Clone()
	s2.Title = "next"
	_ = p.Paint(s2)
	if strings.Contains(rec.all(), "\x1b[22;2t") {
		t.Fatalf("title pushed twice: %q", rec.all())
	}
	rec.reset()
	_ = p.Stop()
	if !strings.Contains(rec.all(), "\x1b[23;2t") {
		t.Fatalf("Stop did not restore title: %q", rec.all())
	}
}

func TestSetMirrorModesAndReset(t *testing.T) {
	p, rec := newTestPainter(20, 3)
	p.SetMirrorModes(false)
	s := blank(20, 3)
	s.Modes = wire.Modes{Private: []int{1, 1000, 1006, 2004}, KeyMode: 2, Keypad: true}
	_ = p.Paint(s)
	out := rec.all()
	for _, bad := range []string{"\x1b[?1h", "\x1b[?1000h", "\x1b[?1006h", "\x1b[?2004h", "\x1b[>4;2m", "\x1b="} {
		if strings.Contains(out, bad) {
			t.Errorf("mirrorModes=false emitted %q in %q", bad, out)
		}
	}

	p.SetMirrorModes(true)
	rec.reset()
	_ = p.Paint(s)
	if !strings.Contains(rec.all(), "\x1b[?1000h") || !strings.Contains(rec.all(), "\x1b[>4;2m") {
		t.Fatalf("mirrorModes=true did not enable modes: %q", rec.all())
	}

	rec.reset()
	if err := p.ResetInputModes(); err != nil {
		t.Fatal(err)
	}
	out = rec.all()
	for _, want := range []string{"\x1b[?1l", "\x1b[?1000l", "\x1b[?1006l", "\x1b[?2004l", "\x1b[>4;0m", "\x1b>"} {
		if strings.Count(out, want) != 1 {
			t.Errorf("ResetInputModes missing %q in %q", want, out)
		}
	}
	rec.reset()
	if err := p.ResetInputModes(); err != nil || len(rec.writes) != 0 {
		t.Fatalf("second ResetInputModes wrote %q (err=%v)", rec.all(), err)
	}
}

func TestNoticeStaysAcrossPaints(t *testing.T) {
	p, rec := newTestPainter(20, 3)
	s := blank(20, 3)
	s.Lines[0] = []byte("0123456789")
	_ = p.Paint(s)
	rec.reset()
	_ = p.Notice("reconnecting")
	out := rec.all()
	if !strings.Contains(out, "\x1b[1;9H") || !strings.Contains(out, "reconnecting") {
		t.Fatalf("overlay not at top-right: %q", out)
	}
	rec.reset()
	_ = p.Notice("reconnecting")
	if len(rec.writes) != 0 {
		t.Fatal("same notice rewritten")
	}
	s2 := s.Clone()
	s2.Lines[0] = []byte("zzz")
	_ = p.Paint(s2)
	if !strings.Contains(rec.all(), "reconnecting") {
		t.Fatalf("notice lost by a paint: %q", rec.all())
	}
	rec.reset()
	s3 := s2.Clone()
	s3.Lines[2] = []byte("q")
	_ = p.Paint(s3)
	if strings.Contains(rec.all(), "reconnecting") {
		t.Fatal("notice redrawn although row 0 did not change")
	}
	rec.reset()
	_ = p.Notice("")
	out = rec.all()
	if strings.Contains(out, "reconnecting") || !strings.Contains(out, "\x1b[1;1H\x1b[0m\x1b[2Kzzz") {
		t.Fatalf("notice not removed by repainting row 0: %q", out)
	}
}

func TestNeverWritesLineBreaks(t *testing.T) {
	r := rand.New(rand.NewPCG(9, 10))
	rec := &recorder{}
	p := NewPainter(rec, 17, 5)
	_ = p.Start()
	for i := range 300 {
		s := randState(r, 12+r.IntN(12), 3+r.IntN(8))
		if i%11 == 0 {
			p.Resize(10+r.IntN(20), 3+r.IntN(6))
		}
		if i%13 == 0 {
			p.Invalidate()
		}
		if i%5 == 0 {
			_ = p.Notice(fragments[r.IntN(len(fragments))])
		}
		_ = p.Paint(s)
	}
	_ = p.Stop()
	if out := rec.all(); strings.ContainsAny(out, "\r\n") {
		t.Fatal("painter wrote a CR or LF")
	}
}

func TestRowsWithLineBreaksAreSanitised(t *testing.T) {
	p, rec := newTestPainter(20, 2)
	s := blank(20, 2)
	s.Lines[0] = []byte("a\r\nb")
	_ = p.Paint(s)
	if strings.ContainsAny(rec.all(), "\r\n") {
		t.Fatal("line break leaked")
	}
}

type failWriter struct{ fail bool }

func (f *failWriter) Write(p []byte) (int, error) {
	if f.fail {
		return 0, errTest
	}
	return len(p), nil
}

var errTest = &testErr{}

type testErr struct{}

func (*testErr) Error() string { return "boom" }

func TestFailedWriteForcesRepaint(t *testing.T) {
	fw := &failWriter{}
	p := NewPainter(fw, 10, 2)
	_ = p.Start()
	s := blank(10, 2)
	s.Lines[0] = []byte("x")
	fw.fail = true
	if err := p.Paint(s); err == nil {
		t.Fatal("want the write error")
	}
	fw.fail = false
	rec := &recorder{}
	p.w = rec
	_ = p.Paint(s)
	if len(rec.writes) != 1 || !strings.Contains(rec.all(), "x") {
		t.Fatal("state after a failed write must be repainted")
	}
}
