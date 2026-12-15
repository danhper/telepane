package bench

import "testing"

func TestFilter(t *testing.T) {
	in := "\x1b[?2026h\x1b[3;1H\x1b[31mALPHA bravo\x1b[0m\x1b]0;title.x\x07\x1b(Bk01\x1b[5;3H7.\x1bkname\x1b\\z"
	var f Filter
	var got []byte
	// Split everywhere, to check the state survives chunk boundaries.
	for i := 0; i < len(in); i += 3 {
		got = f.Append(got, []byte(in[i:min(i+3, len(in))]))
	}
	if want := "bravok017.z"; string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
