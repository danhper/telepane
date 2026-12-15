package tmuxctl_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

func TestCaptureRowsMatchOracle(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`
printf '\033[31mred\033[0m \033[1;32mbold green\033[0m\n'
printf '\033[38;2;10;20;30mtruecolor\033[48;2;200;100;50m bg\033[0m\n'
printf '\033[4:3mcurly\033[0m \033[4:2mdouble\033[0m \033[58;2;255;0;0m\033[4mcoloured\033[0m \033[9mstrike\033[0m\n'
printf '\033]8;;http://example.com\033\\link\033]8;;\033\\ after\n'
printf 'wide \343\201\202\343\201\204 emoji \360\237\216\211 done\n'
printf 'a\tb\n'
printf '\033[44m\033[2K\033[0m\n'
printf 'END'
sleep 600`)
	s.WaitForText(pane, "END")
	c := attach(t, s, "main")
	snap, err := c.Capture(ctxT(t), pane)
	if err != nil {
		t.Fatal(err)
	}
	want := s.CaptureRows(pane)
	if snap.Rows != len(want) || len(snap.Lines) != len(want) {
		t.Fatalf("rows = %d, lines = %d, want %d", snap.Rows, len(snap.Lines), len(want))
	}
	for y := range want {
		if string(snap.Lines[y]) != want[y] {
			t.Errorf("row %d = %q, want %q", y, snap.Lines[y], want[y])
		}
	}
	// Make sure the interesting rows were really exercised.
	for i, sub := range []string{"\x1b[31m", "38;2;10;20;30", "4:3", "\x1b]8;", "あ", "\t", "\x1b[44m"} {
		if !strings.Contains(string(snap.Lines[i]), sub) && i != 5 {
			t.Errorf("row %d = %q lacks %q", i, snap.Lines[i], sub)
		}
	}
	if snap.Cols != 80 || snap.Rows != 24 {
		t.Fatalf("size = %dx%d", snap.Cols, snap.Rows)
	}
}

func TestCaptureModes(t *testing.T) {
	s := tmuxtest.Start(t)
	s.Run("set-option", "-s", "extended-keys", "on")
	pane := s.NewWindow(`printf '\033[?1h\033[?1000h\033[?1006h\033[?2004h\033[?1004h\033[>4;2m\033=READY'; sleep 600`)
	s.WaitForText(pane, "READY")
	c := attach(t, s, "main")
	snap, err := c.Capture(ctxT(t), pane)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{1, 1000, 1004, 1006, 2004}; !slices.Equal(snap.Modes.Private, want) {
		t.Errorf("Private = %v, want %v", snap.Modes.Private, want)
	}
	if snap.Modes.KeyMode != wire.KeyModeExt2 {
		t.Errorf("KeyMode = %d", snap.Modes.KeyMode)
	}
	if !snap.Modes.Keypad || snap.Modes.Alt || snap.Sync || snap.Dead {
		t.Errorf("snapshot = %+v", snap)
	}
	if !snap.Cursor.Visible {
		t.Error("cursor should be visible by default")
	}
	if snap.WindowID == "" || snap.SessionID == "" || snap.WindowPanes != 1 || snap.Zoomed {
		t.Errorf("window fields = %+v", snap)
	}
}

func TestCaptureAltScreenCursorTitleSync(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`printf '\033]2;my|title\007\033[?1049h\033[5;10H\033[?25l\033[3 qX\033[?2026h'; sleep 600`)
	s.WaitForText(pane, "X")
	c := attach(t, s, "main")
	snap, err := c.Capture(ctxT(t), pane)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Modes.Alt || snap.Cursor.Visible || !snap.Sync {
		t.Errorf("alt/visible/sync wrong: %+v", snap)
	}
	if snap.Cursor.X != 10 || snap.Cursor.Y != 4 || snap.Cursor.Shape != wire.CursorUnderline || !snap.Cursor.Blink {
		t.Errorf("cursor = %+v", snap.Cursor)
	}
	if snap.Title != "my|title" {
		t.Errorf("Title = %q", snap.Title)
	}
	if slices.Contains(snap.Modes.Private, 25) || slices.Contains(snap.Modes.Private, 2026) {
		t.Errorf("Private = %v must not list 25 or 2026", snap.Modes.Private)
	}

	pane2 := s.NewWindow(`printf '\033[2 qY'; sleep 600`)
	s.WaitForText(pane2, "Y")
	snap, err = c.Capture(ctxT(t), pane2)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Cursor.Shape != wire.CursorBlock || snap.Cursor.Blink || !snap.Cursor.Visible {
		t.Errorf("cursor = %+v", snap.Cursor)
	}
}

func TestCaptureDeadPane(t *testing.T) {
	s := tmuxtest.Start(t)
	s.Run("set-option", "-g", "remain-on-exit", "on")
	pane := s.NewWindow(`echo bye`)
	s.Eventually("pane to die", func() bool { return s.Display(pane, "#{pane_dead}") == "1" })
	c := attach(t, s, "main")
	snap, err := c.Capture(ctxT(t), pane)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Dead {
		t.Fatalf("Dead = false: %+v", snap)
	}
}

func TestCaptureAfterResize(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewSession("sz", 80, 24, `printf 'hello'; sleep 600`)
	s.WaitForText(pane, "hello")
	c := attach(t, s, "sz")
	snap, err := c.Capture(ctxT(t), pane)
	if err != nil || snap.Rows != 24 {
		t.Fatalf("%v %+v", err, snap)
	}
	s.Run("resize-window", "-t", pane, "-x", "100", "-y", "30")
	snap, err = c.Capture(ctxT(t), pane)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Cols != 100 || snap.Rows != 30 || len(snap.Lines) != 30 {
		t.Fatalf("size = %dx%d with %d lines", snap.Cols, snap.Rows, len(snap.Lines))
	}
	s.Run("resize-window", "-t", pane, "-x", "60", "-y", "10")
	snap, err = c.Capture(ctxT(t), pane)
	if err != nil || len(snap.Lines) != 10 {
		t.Fatalf("%v: %d lines", err, len(snap.Lines))
	}
}

func TestCaptureMissingPane(t *testing.T) {
	s := tmuxtest.Start(t)
	c := attach(t, s, "main")
	_, err := c.Capture(ctxT(t), "%999")
	if !errors.Is(err, tmuxctl.ErrNoPane) {
		t.Fatalf("Capture = %v, want ErrNoPane", err)
	}
	if err := c.SendBytes(ctxT(t), "%999", []byte("x")); !errors.Is(err, tmuxctl.ErrNoPane) {
		t.Fatalf("SendBytes = %v, want ErrNoPane", err)
	}
	// A pane that existed and is gone.
	pane := s.NewWindow("sleep 600")
	if _, err := c.Capture(ctxT(t), pane); err != nil {
		t.Fatal(err)
	}
	s.Run("kill-pane", "-t", pane)
	if _, err := c.Capture(ctxT(t), pane); !errors.Is(err, tmuxctl.ErrNoPane) {
		t.Fatalf("Capture of killed pane = %v", err)
	}
}

// tmux 3.8a prints overline as the SGR parameter "5:3" in capture-pane -e,
// which a terminal reads as blink. Capture repairs it and leaves text alone.
func TestCaptureRepairsOverline(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`printf 'at 15:30 \033[53mover\033[0m \033[1;53mboth\033[0m END'; sleep 600`)
	s.WaitForText(pane, "END")
	c := attach(t, s, "main")
	snap, err := c.Capture(ctxT(t), pane)
	if err != nil {
		t.Fatal(err)
	}
	row := string(snap.Lines[0])
	for _, want := range []string{"at 15:30 ", "\x1b[53mover", "\x1b[1;53mboth"} {
		if !strings.Contains(row, want) {
			t.Errorf("row %q lacks %q", row, want)
		}
	}
	if strings.Contains(row, "5:3m") {
		t.Errorf("row %q still has the broken overline code", row)
	}
}

// A service started by launchd has no locale. tmux then replaces every byte
// outside printable ASCII in what a client prints, unless the client says it
// is UTF-8, which Target does for every invocation.
func TestCaptureWithoutALocale(t *testing.T) {
	for _, name := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		t.Setenv(name, "C")
	}
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`printf 'h\303\251llo \343\201\202 END'; sleep 600`)
	s.WaitForText(pane, "END")
	c := attach(t, s, "main")
	snap, err := c.Capture(ctxT(t), pane)
	if err != nil {
		t.Fatal(err)
	}
	if row := string(snap.Lines[0]); !strings.HasPrefix(row, "héllo あ END") {
		t.Fatalf("row = %q, want the UTF-8 text unchanged", row)
	}
	// One-shot commands too: a control character used as a field separator
	// must survive.
	out, err := s.Target.Run(ctxT(t), "display-message", "-p", "-t", pane, "a\x1fb")
	if err != nil {
		t.Fatal(err)
	}
	if out != "a\x1fb" {
		t.Fatalf("display-message printed %q, want the separator unchanged", out)
	}
}
