package viewer

import "testing"

func TestAdjustMouseY(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		off     int
		maxRows int
		want    string
	}{
		{"no offset", "\x1b[<0;10;3M", 0, 20, "\x1b[<0;10;3M"},
		{"sgr press and release", "a\x1b[<0;10;3M\x1b[<0;10;3mb", 5, 20, "a\x1b[<0;10;8M\x1b[<0;10;8mb"},
		{"sgr clamped", "\x1b[<64;2;18M", 5, 20, "\x1b[<64;2;20M"},
		{"x10 mouse", "\x1b[M !#", 4, 20, "\x1b[M !'"}, // '#' is 35 (y=3) -> 39 ('\'', y=7)
		{"non-mouse csi", "\x1b[1;5D", 5, 20, "\x1b[1;5D"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(adjustMouseY([]byte(tt.in), tt.off, tt.maxRows)); got != tt.want {
				t.Errorf("adjustMouseY(%q, %d, %d) = %q, want %q", tt.in, tt.off, tt.maxRows, got, tt.want)
			}
		})
	}
}
