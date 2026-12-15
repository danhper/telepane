package frame

import (
	"io"
	"strings"
	"testing"
)

func benchState(cols, rows int) *State {
	s := blank(cols, rows)
	for y := range s.Lines {
		s.Lines[y] = []byte("\x1b[38;2;10;200;30m" + strings.Repeat("abcdefghij", cols/10) + "\x1b[0m")
	}
	return s
}

func BenchmarkPaintFullScreen(b *testing.B) {
	const cols, rows = 232, 71
	a, c := benchState(cols, rows), benchState(cols, rows)
	c.Lines[30] = []byte("changed row")
	b.Run("full", func(b *testing.B) {
		p := NewPainter(io.Discard, cols, rows)
		_ = p.Start()
		b.ReportAllocs()
		for b.Loop() {
			p.Invalidate()
			_ = p.Paint(a)
		}
	})
	b.Run("one-row", func(b *testing.B) {
		p := NewPainter(io.Discard, cols, rows)
		_ = p.Start()
		_ = p.Paint(a)
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			if i%2 == 0 {
				_ = p.Paint(c)
			} else {
				_ = p.Paint(a)
			}
		}
	})
}
