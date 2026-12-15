package frame

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/danhper/telepane/internal/wire"
)

// Diff builds the frame that turns prev into cur. With prev nil or of a
// different size the frame is Full and carries every row. Otherwise it carries
// only the rows whose bytes differ. Cursor, Modes, Title, Cols and Rows always
// come from cur. ID and InputSeq are left zero for the caller. changed is
// false only when prev and cur are Equal. Row data is copied.
func Diff(prev, cur *State) (f wire.Frame, changed bool) {
	if cur == nil {
		cur = &State{}
	}
	f = wire.Frame{
		Cols:   cur.Cols,
		Rows:   cur.Rows,
		Cursor: cur.Cursor,
		Modes:  cur.Modes,
		Title:  cur.Title,
	}
	f.Modes.Private = slices.Clone(cur.Modes.Private)
	if prev == nil || prev.Cols != cur.Cols || prev.Rows != cur.Rows || len(prev.Lines) != len(cur.Lines) {
		f.Full = true
		f.Lines = make([]wire.Line, len(cur.Lines))
		for y, l := range cur.Lines {
			f.Lines[y] = wire.Line{Y: y, Data: slices.Clone(l)}
		}
		return f, true
	}
	for y, l := range cur.Lines {
		if !bytes.Equal(prev.Lines[y], l) {
			f.Lines = append(f.Lines, wire.Line{Y: y, Data: slices.Clone(l)})
		}
	}
	return f, !Equal(prev, cur)
}

// Apply returns the state after applying f to prev, without modifying prev.
// prev may be nil only when f is Full. It fails for a non-full frame whose
// size differs from prev, for a row index out of range, and for a full frame
// that does not carry every row exactly once. The result owns its buffers.
func Apply(prev *State, f *wire.Frame) (*State, error) {
	if f.Cols < 0 || f.Rows < 0 {
		return nil, fmt.Errorf("frame: negative size %dx%d", f.Cols, f.Rows)
	}
	var next *State
	if f.Full {
		next = &State{Lines: make([][]byte, f.Rows)}
		seen := make([]bool, f.Rows)
		for _, l := range f.Lines {
			if l.Y < 0 || l.Y >= f.Rows {
				return nil, fmt.Errorf("frame: row %d out of range for %d rows", l.Y, f.Rows)
			}
			if seen[l.Y] {
				return nil, fmt.Errorf("frame: full frame has row %d twice", l.Y)
			}
			seen[l.Y] = true
			next.Lines[l.Y] = slices.Clone(l.Data)
		}
		if len(f.Lines) != f.Rows {
			return nil, fmt.Errorf("frame: full frame has %d rows, want %d", len(f.Lines), f.Rows)
		}
	} else {
		if prev == nil {
			return nil, fmt.Errorf("frame: incremental frame without a previous state")
		}
		if prev.Cols != f.Cols || prev.Rows != f.Rows {
			return nil, fmt.Errorf("frame: incremental frame is %dx%d but the state is %dx%d",
				f.Cols, f.Rows, prev.Cols, prev.Rows)
		}
		if len(prev.Lines) != prev.Rows {
			return nil, fmt.Errorf("frame: previous state has %d lines for %d rows", len(prev.Lines), prev.Rows)
		}
		for _, l := range f.Lines {
			if l.Y < 0 || l.Y >= f.Rows {
				return nil, fmt.Errorf("frame: row %d out of range for %d rows", l.Y, f.Rows)
			}
		}
		next = prev.Clone()
		for _, l := range f.Lines {
			next.Lines[l.Y] = slices.Clone(l.Data)
		}
	}
	next.Cols, next.Rows = f.Cols, f.Rows
	next.Cursor = f.Cursor
	next.Modes = f.Modes
	next.Modes.Private = slices.Clone(f.Modes.Private)
	next.Title = f.Title
	return next, nil
}
