// Package frame diffs screens of a remote pane and paints them onto a local
// terminal. It knows nothing about tmux or the network.
//
// Ownership: State, Diff and Apply never share row buffers with their inputs.
// Every byte slice that goes in or comes out is copied, so a caller may reuse
// or mutate a buffer it passed in, or one it got back, without corrupting any
// other State or Frame.
package frame

import (
	"bytes"
	"slices"

	"github.com/danhper/telepane/internal/wire"
)

// State is a complete screen.
type State struct {
	Cols, Rows int
	// Lines holds exactly Rows entries, each as captured by tmux with
	// escape sequences, starting from default attributes.
	Lines  [][]byte
	Cursor wire.Cursor
	Modes  wire.Modes
	Title  string
}

// Clone returns a deep copy of s. A nil State clones to nil.
func (s *State) Clone() *State {
	if s == nil {
		return nil
	}
	c := *s
	c.Lines = make([][]byte, len(s.Lines))
	for i, l := range s.Lines {
		c.Lines[i] = slices.Clone(l)
	}
	c.Modes.Private = slices.Clone(s.Modes.Private)
	return &c
}

// Equal reports whether a and b hold the same screen. It is nil-safe: two nil
// States are equal and a nil State differs from any other. A nil row and an
// empty row are the same row, as are a nil and an empty Private list.
func Equal(a, b *State) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Cols != b.Cols || a.Rows != b.Rows || a.Title != b.Title ||
		a.Cursor != b.Cursor || !modesEqual(a.Modes, b.Modes) ||
		len(a.Lines) != len(b.Lines) {
		return false
	}
	for i := range a.Lines {
		if !bytes.Equal(a.Lines[i], b.Lines[i]) {
			return false
		}
	}
	return true
}

func modesEqual(a, b wire.Modes) bool {
	return a.Alt == b.Alt && a.KeyMode == b.KeyMode && a.Keypad == b.Keypad &&
		slices.Equal(a.Private, b.Private)
}
