package tmuxctl_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// windowState is everything Unpin promises to restore.
func windowState(s *tmuxtest.Server, window string) string {
	layout := s.Display(window, "#{window_layout} zoomed=#{window_zoomed_flag}")
	opt, _ := s.TryRun("show-options", "-wq", "-t", window, "window-size")
	panes := s.Run("list-panes", "-t", window, "-F", "#{pane_id} #{pane_width}x#{pane_height} active=#{pane_active}")
	return layout + "\nwindow-size:" + opt + "\n" + panes
}

type layoutCase struct {
	name   string
	setup  func(s *tmuxtest.Server, first string) (target string)
	zoomOn string // "target", "other" or ""
}

var layoutCases = []layoutCase{
	{name: "one pane", setup: func(s *tmuxtest.Server, first string) string { return first }},
	{name: "two panes", setup: func(s *tmuxtest.Server, first string) string {
		s.Run("split-window", "-d", "-h", "-b", "-l", "20", "-t", first, "sleep 600")
		return first
	}},
	{name: "three panes", setup: func(s *tmuxtest.Server, first string) string {
		s.Run("split-window", "-d", "-h", "-b", "-l", "20", "-t", first, "sleep 600")
		s.Run("split-window", "-d", "-v", "-l", "8", "-t", first, "sleep 600")
		return first
	}},
	{name: "zoomed on target", zoomOn: "target", setup: func(s *tmuxtest.Server, first string) string {
		s.Run("split-window", "-d", "-h", "-b", "-l", "20", "-t", first, "sleep 600")
		return first
	}},
	{name: "zoomed on other", zoomOn: "other", setup: func(s *tmuxtest.Server, first string) string {
		s.Run("split-window", "-d", "-h", "-b", "-l", "20", "-t", first, "sleep 600")
		return first
	}},
}

func TestPinResizeUnpin(t *testing.T) {
	for _, withClient := range []bool{true, false} {
		for _, lc := range layoutCases {
			name := lc.name
			if !withClient {
				name += " without client"
			}
			t.Run(name, func(t *testing.T) {
				s := tmuxtest.Start(t)
				first := s.NewSession("desk", 100, 30, "sleep 600")
				if withClient {
					s.AttachClient("desk", 100, 31)
					s.Eventually("window to follow client", func() bool {
						return s.Display(first, "#{window_width}x#{window_height}") == "100x30"
					})
				}
				target := lc.setup(s, first)
				window := s.Display(target, "#{window_id}")
				switch lc.zoomOn {
				case "target":
					s.Run("resize-pane", "-Z", "-t", target)
				case "other":
					other := s.Run("list-panes", "-t", window, "-F", "#{pane_id}", "-f", "#{!=:#{pane_id},"+target+"}")
					s.Run("resize-pane", "-Z", "-t", strings.Fields(other)[0])
				}
				before := windowState(s, window)

				c := attach(t, s, "desk")
				pin, err := c.Pin(ctxT(t), target, 57, 17, "owner-1")
				if err != nil {
					t.Fatal(err)
				}
				size := func() string { return s.Display(target, "#{pane_width}x#{pane_height}") }
				if got := size(); got != "57x17" {
					t.Fatalf("after Pin: %s", got)
				}
				if got := s.Display(window, "#{@telepane_pin}"); !strings.Contains(got, "owner-1") {
					t.Fatalf("pin option = %q", got)
				}
				if err := c.Resize(ctxT(t), pin, 70, 20); err != nil {
					t.Fatal(err)
				}
				if got := size(); got != "70x20" {
					t.Fatalf("after Resize: %s", got)
				}
				if err := c.Unpin(ctxT(t), pin); err != nil {
					t.Fatal(err)
				}
				if got := windowState(s, window); got != before {
					t.Fatalf("state after Unpin differs\nbefore:\n%s\nafter:\n%s", before, got)
				}
				if got := s.Display(window, "#{@telepane_pin}"); got != "" {
					t.Fatalf("pin option left behind: %q", got)
				}
			})
		}
	}
}

func TestPinMissingPane(t *testing.T) {
	s := tmuxtest.Start(t)
	c := attach(t, s, "main")
	if _, err := c.Pin(ctxT(t), "%999", 80, 24, "o"); !errors.Is(err, tmuxctl.ErrNoPane) {
		t.Fatalf("Pin = %v, want ErrNoPane", err)
	}
}

func TestPinTwiceKeepsOriginalState(t *testing.T) {
	s := tmuxtest.Start(t)
	first := s.NewSession("desk", 100, 30, "sleep 600")
	s.Run("split-window", "-d", "-h", "-b", "-l", "20", "-t", first, "sleep 600")
	window := s.Display(first, "#{window_id}")
	before := windowState(s, window)
	c := attach(t, s, "desk")
	if _, err := c.Pin(ctxT(t), first, 50, 15, "old"); err != nil {
		t.Fatal(err)
	}
	// A restarted daemon pins again without having unpinned.
	pin, err := c.Pin(ctxT(t), first, 60, 16, "new")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Display(first, "#{pane_width}x#{pane_height}"); got != "60x16" {
		t.Fatalf("size = %s", got)
	}
	if err := c.Unpin(ctxT(t), pin); err != nil {
		t.Fatal(err)
	}
	if got := windowState(s, window); got != before {
		t.Fatalf("before:\n%s\nafter:\n%s", before, got)
	}
}

func TestSweepPins(t *testing.T) {
	s := tmuxtest.Start(t)
	a := s.NewSession("a", 100, 30, "sleep 600")
	s.Run("split-window", "-d", "-h", "-b", "-l", "20", "-t", a, "sleep 600")
	b := s.NewSession("b", 100, 30, "sleep 600")
	wa, wb := s.Display(a, "#{window_id}"), s.Display(b, "#{window_id}")
	beforeA := windowState(s, wa)

	ca, cb := attach(t, s, "a"), attach(t, s, "b")
	if _, err := ca.Pin(ctxT(t), a, 50, 15, "dead-owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := cb.Pin(ctxT(t), b, 40, 12, "live-owner"); err != nil {
		t.Fatal(err)
	}
	n, err := tmuxctl.SweepPins(ctxT(t), s.Target, func(owner string) bool { return owner == "live-owner" })
	if err != nil || n != 1 {
		t.Fatalf("SweepPins = %d, %v", n, err)
	}
	if got := windowState(s, wa); got != beforeA {
		t.Fatalf("dead pin not released\nbefore:\n%s\nafter:\n%s", beforeA, got)
	}
	if s.Display(wa, "#{@telepane_pin}") != "" {
		t.Fatal("dead pin option left")
	}
	if got := s.Display(b, "#{pane_width}x#{pane_height}"); got != "40x12" {
		t.Fatalf("live pin was touched: %s", got)
	}
	if n, err := tmuxctl.SweepPins(ctxT(t), s.Target, func(string) bool { return true }); err != nil || n != 0 {
		t.Fatalf("second sweep = %d, %v", n, err)
	}
	_ = wb
}

func TestSessionOf(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewSession("x", 80, 24, "sleep 600")
	got, err := tmuxctl.SessionOf(ctxT(t), s.Target, pane)
	if err != nil || got != s.Display(pane, "#{session_id}") {
		t.Fatalf("SessionOf = %q, %v", got, err)
	}
	if _, err := tmuxctl.SessionOf(ctxT(t), s.Target, "%999"); !errors.Is(err, tmuxctl.ErrNoPane) {
		t.Fatalf("SessionOf missing = %v", err)
	}
}
