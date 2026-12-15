package frame

import (
	"math/rand/v2"
	"strings"

	"github.com/danhper/telepane/internal/wire"
)

var fragments = []string{
	"hello", " ", "  ", "world", "\x1b[31m", "\x1b[0m", "\x1b[1;4m", "\x1b[38;2;1;2;3m",
	"\x1b[4:3m", "\x1b]8;;http://x.example\x1b\\", "\x1b]8;;\x1b\\", "\t", "漢字", "😀", "é",
	"\x1b[44m", "x", "0123456789",
}

// randState builds a State with rows made of random fragments. Rows never
// contain CR or LF, as tmux captures never do.
func randState(r *rand.Rand, cols, rows int) *State {
	s := &State{Cols: cols, Rows: rows, Lines: make([][]byte, rows)}
	for y := range s.Lines {
		var sb strings.Builder
		for range r.IntN(8) {
			sb.WriteString(fragments[r.IntN(len(fragments))])
		}
		s.Lines[y] = []byte(sb.String())
	}
	s.Cursor = wire.Cursor{
		X: r.IntN(cols + 2), Y: r.IntN(rows + 2), Visible: r.IntN(4) != 0,
		Shape: r.IntN(4), Blink: r.IntN(2) == 0,
	}
	for _, m := range []int{1, 7, 25, 1000, 1002, 1003, 1004, 1005, 1006, 2004, 2026, 2031} {
		if r.IntN(3) == 0 {
			s.Modes.Private = append(s.Modes.Private, m)
		}
	}
	s.Modes.KeyMode = r.IntN(3)
	s.Modes.Keypad = r.IntN(2) == 0
	s.Modes.Alt = r.IntN(2) == 0
	if r.IntN(3) == 0 {
		s.Title = "title\x07 " + fragments[r.IntN(len(fragments))]
	}
	return s
}

// mutate returns a copy of s with a few rows replaced and sometimes a changed
// cursor or mode.
func mutate(r *rand.Rand, s *State) *State {
	c := s.Clone()
	for range r.IntN(4) {
		c.Lines[r.IntN(len(c.Lines))] = []byte(fragments[r.IntN(len(fragments))])
	}
	if r.IntN(3) == 0 {
		c.Cursor.X = r.IntN(c.Cols)
	}
	return c
}

type recorder struct{ writes [][]byte }

func (r *recorder) Write(p []byte) (int, error) {
	r.writes = append(r.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (r *recorder) all() string {
	var sb strings.Builder
	for _, w := range r.writes {
		sb.Write(w)
	}
	return sb.String()
}

func (r *recorder) reset() { r.writes = nil }
