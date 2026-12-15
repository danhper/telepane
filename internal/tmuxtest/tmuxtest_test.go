package tmuxtest

import (
	"strings"
	"testing"
)

func TestStartIsIsolated(t *testing.T) {
	s := Start(t)
	if !s.Target.Explicit() {
		t.Fatal("test server must have an explicit socket")
	}
	pane := s.NewWindow(`printf '\033[31mred\033[0m plain\n'; sleep 600`)
	s.WaitForText(pane, "red plain")
	if got := s.CaptureText(pane); got != "red plain" {
		t.Fatalf("CaptureText = %q", got)
	}
	rows := s.CaptureRows(pane)
	if len(rows) != 24 {
		t.Fatalf("got %d rows, want 24", len(rows))
	}
	if !strings.HasPrefix(rows[0], "\x1b[31mred") {
		t.Fatalf("row 0 = %q, want it to start with the colour sequence", rows[0])
	}
	if s.Display(pane, "#{session_name}") != "main" {
		t.Fatal("window should be in session main")
	}
}

func TestAttachClientSizesTheWindow(t *testing.T) {
	s := Start(t)
	pane := s.NewSession("desk", 80, 24, "sleep 600")
	c := s.AttachClient("desk", 100, 31)
	// One row goes to the status line.
	s.Eventually("window to take the client's size", func() bool {
		return s.Display(pane, "#{window_width}x#{window_height}") == "100x30"
	})
	c.Resize(90, 21)
	s.Eventually("window to follow a resize", func() bool {
		return s.Display(pane, "#{window_width}x#{window_height}") == "90x20"
	})
	c.Close()
	c.Close()
	s.Eventually("client to detach", func() bool { return s.regularClients() == 0 })
}

func TestNewSessionSize(t *testing.T) {
	s := Start(t)
	pane := s.NewSession("big", 120, 40, "sleep 600")
	if got := s.Display(pane, "#{pane_width}x#{pane_height}"); got != "120x40" {
		t.Fatalf("size = %s, want 120x40", got)
	}
}
