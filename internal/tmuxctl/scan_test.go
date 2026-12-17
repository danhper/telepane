package tmuxctl

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

// collect feeds the chunks to a fresh scanner, all at the same instant, and
// returns what it reported as "bell" and "clip:<text>".
func collect(chunks ...[]byte) []string {
	var out []string
	s := &scanner{emit: func(sig Signal) {
		switch sig.Kind {
		case SignalBell:
			out = append(out, "bell")
		case SignalClipboard:
			out = append(out, "clip:"+string(sig.Data))
		}
	}}
	now := time.Unix(1000, 0)
	for _, c := range chunks {
		s.feed(c, now)
	}
	return out
}

func osc52(text, term string) string {
	return "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + term
}

func TestScannerSequences(t *testing.T) {
	big := strings.Repeat("x", MaxClipboard+1)
	cases := []struct {
		name, in string
		want     []string
	}{
		{"plain text", "hello world", nil},
		{"bell", "a\x07b", []string{"bell"}},
		{"osc52 bel", "x" + osc52("hello", "\x07") + "y", []string{"clip:hello"}},
		{"osc52 st", osc52("hello", "\x1b\\"), []string{"clip:hello"}},
		{"osc52 empty selection", "\x1b]52;;" + base64.StdEncoding.EncodeToString([]byte("hi")) + "\x07", []string{"clip:hi"}},
		{"osc52 primary", "\x1b]52;p;" + base64.StdEncoding.EncodeToString([]byte("hi")) + "\x07", []string{"clip:hi"}},
		{"osc52 unpadded", "\x1b]52;c;aGk\x07", []string{"clip:hi"}},
		{"osc52 utf8", osc52("héllo 🙂", "\x07"), []string{"clip:héllo 🙂"}},
		{"osc52 query", "\x1b]52;c;?\x07", nil},
		{"osc52 empty", "\x1b]52;c;\x07", nil},
		{"osc52 not base64", "\x1b]52;c;!!!!\x07", nil},
		{"osc52 no data part", "\x1b]52\x07", nil},
		{"title bel is no bell", "\x1b]2;title\x07", nil},
		{"title st", "\x1b]0;title\x1b\\", nil},
		{"osc 520 is not 52", "\x1b]520;c;aGk=\x07", nil},
		{"osc 5 is not 52", "\x1b]5;c;aGk=\x07", nil},
		{"two in a row", osc52("one", "\x07") + "\x07" + osc52("two", "\x1b\\"), []string{"clip:one", "bell", "clip:two"}},
		{"dcs bel is data", "\x1bPq\x07data\x1b\\", nil},
		{"apc bel ends it", "\x1b_Gx\x07\x07", []string{"bell"}},
		{"tmux title bel", "\x1bkname\x07", nil},
		{"csi bel rings", "\x1b[1\x07m", []string{"bell"}},
		{"esc bel rings", "\x1b\x07", []string{"bell"}},
		{"cancelled osc", "\x1b]52;c;aGk=\x18\x07", []string{"bell"}},
		{"osc cut by esc", "\x1b]52;c;aGk=\x1b[m\x07", []string{"bell"}},
		{"bel ends osc52, does not ring", "\x1b]52;c;aG\x07", []string{"clip:h"}},
		{"oversized", osc52(big, "\x07") + osc52("after", "\x07"), []string{"clip:after"}},
		{"largest", osc52(big[:MaxClipboard], "\x07"), []string{"clip:" + big[:MaxClipboard]}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := collect([]byte(c.in))
			if fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Fatalf("got %.80q, want %.80q", got, c.want)
			}
		})
	}
}

// Every sequence gives the same result however its bytes are split.
func TestScannerSplitAtEveryByte(t *testing.T) {
	inputs := []string{
		"a" + osc52("hello", "\x07") + "b\x07",
		osc52("hello world", "\x1b\\") + "z",
		"\x1b]2;t\x07\x1bPq\x07\x1b\\" + osc52("x", "\x1b\\"),
		"\x1b]520;c;aGk=\x07" + osc52("ok", "\x07"),
	}
	for _, in := range inputs {
		want := fmt.Sprint(collect([]byte(in)))
		for i := 0; i <= len(in); i++ {
			if got := fmt.Sprint(collect([]byte(in[:i]), []byte(in[i:]))); got != want {
				t.Fatalf("%q split at %d: got %s, want %s", in, i, got, want)
			}
		}
		// And one byte at a time.
		var chunks [][]byte
		for i := range len(in) {
			chunks = append(chunks, []byte{in[i]})
		}
		if got := fmt.Sprint(collect(chunks...)); got != want {
			t.Fatalf("%q byte by byte: got %s, want %s", in, got, want)
		}
	}
}

func TestScannerBellRateLimit(t *testing.T) {
	n := 0
	s := &scanner{emit: func(Signal) { n++ }}
	t0 := time.Unix(1000, 0)
	s.feed([]byte("\x07\x07\x07"), t0)
	s.feed([]byte("\x07"), t0.Add(BellInterval-time.Millisecond))
	if n != 1 {
		t.Fatalf("%d bells within the interval, want 1", n)
	}
	s.feed([]byte("\x07"), t0.Add(BellInterval))
	if n != 2 {
		t.Fatalf("%d bells after the interval, want 2", n)
	}
}

// An oversized payload is not kept while it arrives.
func TestScannerOversizedBounded(t *testing.T) {
	s := &scanner{emit: func(Signal) { t.Fatal("unexpected signal") }}
	now := time.Now()
	s.feed([]byte("\x1b]52;c;"), now)
	chunk := bytes.Repeat([]byte("QUFB"), 64<<10)
	for range 10 {
		s.feed(chunk, now)
	}
	if len(s.payload) > maxOSC52 || cap(s.payload) > 2*maxOSC52 {
		t.Fatalf("payload holds %d bytes (cap %d)", len(s.payload), cap(s.payload))
	}
	s.feed([]byte("\x07"), now)
}

func TestUnescaper(t *testing.T) {
	in := `x\033]52;c;aGk=\007y\134\134 é`
	want := "x\x1b]52;c;aGk=\x07y\\\\ é"
	u := newUnescaper()
	if got := string(u.decode([]byte(in))); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := 0; i <= len(in); i++ {
		u := newUnescaper()
		got := string(u.decode([]byte(in[:i])))
		got += string(u.decode([]byte(in[i:])))
		if got != want {
			t.Fatalf("split at %d: got %q", i, got)
		}
	}
}
