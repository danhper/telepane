package tmuxctl_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/danhper/telepane/internal/tmuxtest"
)

func TestSendBytesExact(t *testing.T) {
	for _, ext := range []bool{false, true} {
		name := "legacy"
		if ext {
			name = "extended-keys"
		}
		t.Run(name, func(t *testing.T) {
			s := tmuxtest.Start(t)
			prelude := ""
			if ext {
				s.Run("set-option", "-s", "extended-keys", "on")
				prelude = `printf '\033[>4;2m'; `
			}
			sink := filepath.Join(t.TempDir(), "sink")
			pane := s.NewWindow(prelude + `stty raw -echo; echo READY; exec cat > ` + sink)
			s.WaitForText(pane, "READY")
			c := attach(t, s, "main")

			all := make([]byte, 256)
			for i := range all {
				all[i] = byte(i)
			}
			var paste []byte
			for i := range 10000 {
				paste = append(paste, byte('a'+i%26))
			}
			cases := [][]byte{
				[]byte("hello"),
				[]byte("\x1b[A\x1b[1;5C\x1bOP"),
				[]byte("\x1b"),
				{0},
				{0x7f},
				{0x80, 0xff, 0xc3, 0x28},
				[]byte("héllo 日本語 🎉"),
				[]byte("\r\n\t\x03\x04"),
				all,
				paste,
				[]byte("\x1b[200~pasted\x1b[201~"),
			}
			var want []byte
			for _, data := range cases {
				if err := c.SendBytes(ctxT(t), pane, data); err != nil {
					t.Fatal(err)
				}
				want = append(want, data...)
				tmuxtest.Eventually(t, "bytes to arrive", func() bool {
					got, _ := os.ReadFile(sink)
					return len(got) >= len(want)
				})
				got, _ := os.ReadFile(sink)
				if !bytes.Equal(got, want) {
					t.Fatalf("after %q: got %d bytes, want %d; first difference at %d",
						data[:min(len(data), 16)], len(got), len(want), firstDiff(got, want))
				}
			}
			if err := c.SendBytes(ctxT(t), pane, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

func TestSendBytesLeavesCopyMode(t *testing.T) {
	s := tmuxtest.Start(t)
	sink := filepath.Join(t.TempDir(), "sink")
	pane := s.NewWindow(`stty raw -echo; echo READY; exec cat > ` + sink)
	s.WaitForText(pane, "READY")
	c := attach(t, s, "main")
	for _, mode := range [][]string{{"copy-mode", "-t", pane}, {"choose-tree", "-t", pane}} {
		s.Run(mode...)
		if got := s.Display(pane, "#{pane_in_mode}"); got != "1" {
			t.Fatalf("%s: pane_in_mode = %s", mode[0], got)
		}
		if err := c.SendBytes(ctxT(t), pane, []byte(mode[0]+" ")); err != nil {
			t.Fatal(err)
		}
		if got := s.Display(pane, "#{pane_in_mode}"); got != "0" {
			t.Fatalf("%s: still in a mode after input", mode[0])
		}
	}
	tmuxtest.Eventually(t, "input to reach the program", func() bool {
		got, _ := os.ReadFile(sink)
		return string(got) == "copy-mode choose-tree "
	})
}

func TestSendBytesLargePaste(t *testing.T) {
	s := tmuxtest.Start(t)
	sink := filepath.Join(t.TempDir(), "sink")
	pane := s.NewWindow(`stty raw -echo; echo READY; exec cat > ` + sink)
	s.WaitForText(pane, "READY")
	c := attach(t, s, "main")
	paste := make([]byte, 200_000)
	for i := range paste {
		paste[i] = byte(' ' + i%90)
	}
	if err := c.SendBytes(ctxT(t), pane, paste); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "the paste to arrive", func() bool {
		got, _ := os.ReadFile(sink)
		return len(got) >= len(paste)
	})
	if got, _ := os.ReadFile(sink); !bytes.Equal(got, paste) {
		t.Fatalf("got %d bytes, first difference at %d", len(got), firstDiff(got, paste))
	}
}
