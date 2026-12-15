package frame

import (
	"math/rand/v2"
	"testing"

	"github.com/danhper/telepane/internal/wire"
)

func TestDiffApplyRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 500 {
		a := randState(r, 20, 6)
		b := randState(r, 20, 6)
		if i%3 == 0 {
			b = mutate(r, a)
		}
		if i%7 == 0 {
			b = randState(r, 21, 6)
		}
		f, changed := Diff(a, b)
		if changed != !Equal(a, b) {
			t.Fatalf("changed = %v but Equal = %v", changed, Equal(a, b))
		}
		got, err := Apply(a, &f)
		if err != nil {
			t.Fatal(err)
		}
		if !Equal(got, b) {
			t.Fatalf("Apply(a, Diff(a, b)) != b\n got %+v\nwant %+v", got, b)
		}
		same, changed := Diff(a, a.Clone())
		if changed || len(same.Lines) != 0 || same.Full {
			t.Fatalf("Diff(a, a) = %+v changed=%v", same, changed)
		}
	}
}

func TestDiffFullWhenNoPrevOrResized(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	a := randState(r, 10, 4)
	if f, ch := Diff(nil, a); !f.Full || !ch || len(f.Lines) != 4 {
		t.Fatalf("nil prev: %+v %v", f, ch)
	}
	b := randState(r, 12, 4)
	if f, _ := Diff(a, b); !f.Full || len(f.Lines) != 4 {
		t.Fatalf("resize: %+v", f)
	}
	got, err := Apply(nil, &wire.Frame{Full: true, Cols: 10, Rows: 4,
		Lines: []wire.Line{{Y: 3}, {Y: 2}, {Y: 1}, {Y: 0}}})
	if err != nil || got.Rows != 4 {
		t.Fatalf("full without prev: %v %v", got, err)
	}
}

func TestDiffOnlyChangedRows(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	a := randState(r, 10, 5)
	b := a.Clone()
	b.Lines[3] = []byte("changed")
	f, _ := Diff(a, b)
	if f.Full || len(f.Lines) != 1 || f.Lines[0].Y != 3 || string(f.Lines[0].Data) != "changed" {
		t.Fatalf("frame = %+v", f)
	}
}

func TestApplyErrors(t *testing.T) {
	prev := &State{Cols: 4, Rows: 2, Lines: [][]byte{nil, nil}}
	cases := map[string]struct {
		prev *State
		f    wire.Frame
	}{
		"incremental without prev": {nil, wire.Frame{Cols: 4, Rows: 2}},
		"size mismatch":            {prev, wire.Frame{Cols: 5, Rows: 2}},
		"row out of range":         {prev, wire.Frame{Cols: 4, Rows: 2, Lines: []wire.Line{{Y: 2}}}},
		"negative row":             {prev, wire.Frame{Cols: 4, Rows: 2, Lines: []wire.Line{{Y: -1}}}},
		"full missing row":         {nil, wire.Frame{Full: true, Cols: 4, Rows: 2, Lines: []wire.Line{{Y: 0}}}},
		"full duplicate row":       {nil, wire.Frame{Full: true, Cols: 4, Rows: 2, Lines: []wire.Line{{Y: 0}, {Y: 0}}}},
		"full row out of range":    {nil, wire.Frame{Full: true, Cols: 4, Rows: 2, Lines: []wire.Line{{Y: 0}, {Y: 5}}}},
		"full extra row":           {nil, wire.Frame{Full: true, Cols: 4, Rows: 1, Lines: []wire.Line{{Y: 0}, {Y: 0}}}},
	}
	for name, c := range cases {
		if _, err := Apply(c.prev, &c.f); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestNoAliasing(t *testing.T) {
	a := &State{Cols: 5, Rows: 2, Lines: [][]byte{[]byte("one"), []byte("two")}}
	b := a.Clone()
	b.Lines[0] = []byte("ONE")
	f, _ := Diff(a, b)
	got, err := Apply(a, &f)
	if err != nil {
		t.Fatal(err)
	}
	f.Lines[0].Data[0] = 'X'
	b.Lines[0][1] = 'Y'
	a.Lines[1][0] = 'Z'
	if string(got.Lines[0]) != "ONE" || string(got.Lines[1]) != "two" {
		t.Fatalf("result corrupted by later mutation: %q", got.Lines)
	}
	c := got.Clone()
	c.Lines[0][0] = 'Q'
	if got.Lines[0][0] != 'O' {
		t.Fatal("Clone shares row buffers")
	}
}

func TestEqualNilSafe(t *testing.T) {
	s := &State{Cols: 1, Rows: 1, Lines: [][]byte{nil}}
	if !Equal(nil, nil) || Equal(nil, s) || Equal(s, nil) {
		t.Fatal("nil handling")
	}
	t2 := &State{Cols: 1, Rows: 1, Lines: [][]byte{{}}}
	if !Equal(s, t2) {
		t.Fatal("nil row and empty row should be equal")
	}
}
