package tmuxctl_test

import (
	"errors"
	"slices"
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

// pin pins pane the way the server's registry does: read the window, save its
// state, apply.
func pin(t *testing.T, s *tmuxtest.Server, pane string, cols, rows int, owner string) tmuxctl.PinState {
	t.Helper()
	w, err := tmuxctl.ReadWindow(ctxT(t), s.Target, pane)
	if err != nil {
		t.Fatal(err)
	}
	st := w.State(owner)
	if err := tmuxctl.ApplyPin(ctxT(t), s.Target, w, st, pane, cols, rows); err != nil {
		t.Fatal(err)
	}
	return st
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

				st := pin(t, s, target, 57, 17, "owner-1")
				size := func() string { return s.Display(target, "#{pane_width}x#{pane_height}") }
				if got := size(); got != "57x17" {
					t.Fatalf("after pin: %s", got)
				}
				if got := s.Display(window, "#{@telepane_pin}"); !strings.Contains(got, "owner-1") {
					t.Fatalf("pin option = %q", got)
				}
				// A resize is a pin of a window that is pinned already.
				pin(t, s, target, 70, 20, "owner-1")
				if got := size(); got != "70x20" {
					t.Fatalf("after resize: %s", got)
				}
				if err := tmuxctl.ReleasePin(ctxT(t), s.Target, st); err != nil {
					t.Fatal(err)
				}
				if got := windowState(s, window); got != before {
					t.Fatalf("state after release differs\nbefore:\n%s\nafter:\n%s", before, got)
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
	if _, err := tmuxctl.ReadWindow(ctxT(t), s.Target, "%999"); !errors.Is(err, tmuxctl.ErrNoPane) {
		t.Fatalf("ReadWindow = %v, want ErrNoPane", err)
	}
}

func TestReleaseGoneWindow(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow("sleep 600")
	st := pin(t, s, pane, 40, 10, "o")
	s.Run("kill-window", "-t", st.Window)
	if err := tmuxctl.ReleasePin(ctxT(t), s.Target, st); err != nil {
		t.Fatalf("releasing a window that is gone: %v", err)
	}
}

func TestReleaseWithStaleLayout(t *testing.T) {
	s := tmuxtest.Start(t)
	first := s.NewSession("desk", 100, 30, "sleep 600")
	other := s.Run("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", first, "sleep 600")
	st := pin(t, s, first, 40, 10, "o")
	// The saved layout no longer fits and the saved active pane is gone; the
	// rest of the restore must still happen.
	s.Run("kill-pane", "-t", other)
	s.Run("split-window", "-d", "-t", first, "sleep 600")
	s.Run("split-window", "-d", "-t", first, "sleep 600")
	if err := tmuxctl.ReleasePin(ctxT(t), s.Target, st); err != nil {
		t.Fatal(err)
	}
	if got := s.Display(first, "#{@telepane_pin}|#{window_zoomed_flag}"); got != "|0" {
		t.Fatalf("after release: %s", got)
	}
	if opt, _ := s.TryRun("show-options", "-wqv", "-t", first, "window-size"); opt != "" {
		t.Fatalf("window-size still set: %q", opt)
	}
}

func TestPinTwiceKeepsOriginalState(t *testing.T) {
	s := tmuxtest.Start(t)
	first := s.NewSession("desk", 100, 30, "sleep 600")
	s.Run("split-window", "-d", "-h", "-b", "-l", "20", "-t", first, "sleep 600")
	window := s.Display(first, "#{window_id}")
	before := windowState(s, window)
	pin(t, s, first, 50, 15, "old")
	// A restarted daemon pins again without having unpinned.
	st := pin(t, s, first, 60, 16, "new")
	if got := s.Display(first, "#{pane_width}x#{pane_height}"); got != "60x16" {
		t.Fatalf("size = %s", got)
	}
	if err := tmuxctl.ReleasePin(ctxT(t), s.Target, st); err != nil {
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
	wa := s.Display(a, "#{window_id}")
	beforeA := windowState(s, wa)

	pin(t, s, a, 50, 15, "dead-owner")
	pin(t, s, b, 40, 12, "live-owner")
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
}

func TestHostStateDeskActivity(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewSession("work", 100, 30, "sleep 600")
	window := s.Display(pane, "#{window_id}")
	// The desk sits in a session grouped with the one that holds the pane.
	s.Run("new-session", "-d", "-t", "work", "-s", "desk")
	s.Run("new-session", "-d", "-s", "elsewhere", "sleep 600")
	s.AttachClient("desk", 100, 31)
	s.AttachClient("elsewhere", 100, 31)
	attach(t, s, "work")

	hs, err := tmuxctl.ReadHostState(ctxT(t), s.Target)
	if err != nil {
		t.Fatal(err)
	}
	if hs.PaneWindow[pane] != window {
		t.Fatalf("pane %s is in %q, want %s", pane, hs.PaneWindow[pane], window)
	}
	want := []string{s.Display("work:", "#{session_id}"), s.Display("desk:", "#{session_id}")}
	if got := hs.WindowSessions[window]; !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("window %s is linked into %v, want %v", window, got, want)
	}
	if hs.DeskActivity(window) == 0 {
		t.Fatalf("no desk activity for %s: %+v", window, hs.Clients)
	}

	// Switching the desk client to another window in the same session stops
	// reporting desk activity for the original window.
	otherPane := s.Run("new-window", "-P", "-F", "#{pane_id}", "-t", "desk:", "sleep 600")
	otherWin := s.Display(otherPane, "#{window_id}")
	hs, err = tmuxctl.ReadHostState(ctxT(t), s.Target)
	if err != nil {
		t.Fatal(err)
	}
	if got := hs.DeskActivity(window); got != 0 {
		t.Fatalf("desk activity for unfocused window %s = %d, want 0", window, got)
	}
	if got := hs.DeskActivity(otherWin); got == 0 {
		t.Fatalf("no desk activity for focused window %s", otherWin)
	}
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
