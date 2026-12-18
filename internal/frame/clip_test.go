package frame

import (
	"strings"
	"testing"
)

func TestClipRow(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		maxCols int
		want    string
	}{
		{"plain", "abcdefghij", 5, "abcde"},
		{"exact", "abcde", 5, "abcde"},
		{"sgr preserved", "\x1b[31mabcdef\x1b[0m", 4, "\x1b[31mabcd"},
		{"osc8 preserved", "\x1b]8;;https://example.com\x1b\\hello world\x1b]8;;\x1b\\", 5, "\x1b]8;;https://example.com\x1b\\hello"},
		{"wide char boundary", "a日本語", 4, "a日"}, // 1 + 2 = 3; adding 本 would be 5 > 4
		{"wide char exact", "日本", 4, "日本"},
		{"tab clipped", "a\tb", 6, "a     "},
		{"crlf stripped", "ab\r\ncdef", 4, "abcd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(clipRow([]byte(tt.in), tt.maxCols)); got != tt.want {
				t.Errorf("clipRow(%q, %d) = %q, want %q", tt.in, tt.maxCols, got, tt.want)
			}
		})
	}
}

func TestPaintClipsWideRemoteRows(t *testing.T) {
	p, rec := newTestPainter(5, 2)
	s := blank(10, 2)
	s.Lines[0] = []byte("\x1b[32m0123456789\x1b[0m")
	s.Lines[1] = []byte("a日本語z")
	if err := p.Paint(s); err != nil {
		t.Fatal(err)
	}
	out := rec.all()
	if !strings.Contains(out, "\x1b[32m01234\x1b[0m") || strings.Contains(out, "56789") {
		t.Fatalf("row 0 was not clipped: %q", out)
	}
	if !strings.Contains(out, "a日本") || strings.Contains(out, "語") {
		t.Fatalf("row 1 wide chars not clipped: %q", out)
	}
}

func TestNoticeResizeAndClearBeforePaint(t *testing.T) {
	p, rec := newTestPainter(20, 3)
	_ = p.Notice("connecting...")
	rec.reset()
	// Resize makes p.known = false; redrawing notice must clear row 0 first.
	p.Resize(15, 3)
	if err := p.Notice("connecting..."); err != nil {
		t.Fatal(err)
	}
	out := rec.all()
	if !strings.Contains(out, "\x1b[1;1H\x1b[0m\x1b[2K") || !strings.Contains(out, "connecting...") {
		t.Fatalf("resize notice did not clear row 0: %q", out)
	}
	rec.reset()
	// Clearing the notice while still !p.known must erase row 0.
	if err := p.Notice(""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.all(), "\x1b[1;1H\x1b[0m\x1b[2K") {
		t.Fatalf("clearing notice when !known did not clear row 0: %q", rec.all())
	}
}

func TestNoticeWideChars(t *testing.T) {
	p, rec := newTestPainter(10, 2)
	_ = p.Notice("日本語") // 6 display cells -> starts at column 5 (10 - 6 + 1)
	if !strings.Contains(rec.all(), "\x1b[1;5H\x1b[0;7m日本語\x1b[0m") {
		t.Fatalf("wide notice mispositioned: %q", rec.all())
	}
}
