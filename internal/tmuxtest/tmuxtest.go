// Package tmuxtest starts isolated tmux servers for tests. A server from Start
// runs on its own socket, with no config file, and is killed when the test
// ends. Tests must never reach a tmux server any other way.
package tmuxtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
)

// RequireEnv, when set, turns "tmux missing or too old" from a skip into a
// failure. CI sets it so the tmux tests cannot silently stop running.
const RequireEnv = "TELEPANE_REQUIRE_TMUX"

// Timeout bounds the waiting helpers.
const Timeout = 10 * time.Second

// Server is an isolated tmux server with one session named "main".
type Server struct {
	t      testing.TB
	Target tmuxctl.Target
}

// Start launches an isolated tmux server. The test is skipped when tmux is
// missing or too old, or failed if RequireEnv is set.
func Start(t testing.TB) *Server {
	t.Helper()
	ctx := context.Background()
	v, err := tmuxctl.Target{}.Version(ctx)
	if err != nil || !v.Supported() {
		reason := "tmux not found"
		if err == nil {
			reason = "tmux " + v.Raw + " is older than the 3.8 these tests need"
		} else if !errors.Is(err, tmuxctl.ErrNoTmux) {
			reason = err.Error()
		}
		if os.Getenv(RequireEnv) != "" {
			t.Fatalf("%s (and %s is set)", reason, RequireEnv)
		}
		t.Skip(reason)
	}

	// A short directory: unix socket paths are limited to about 100 bytes and
	// t.TempDir() is too long on macOS.
	dir, err := os.MkdirTemp("/tmp", "tp")
	if err != nil {
		t.Fatalf("tmuxtest: %v", err)
	}
	s := &Server{t: t, Target: tmuxctl.Target{SocketPath: filepath.Join(dir, "s")}}
	t.Cleanup(func() {
		_, _ = s.Target.Run(context.Background(), "kill-server")
		os.RemoveAll(dir)
	})

	// -f /dev/null keeps the developer's tmux.conf out. The first window holds
	// the server open; tests add their own windows.
	s.Run("-f", "/dev/null", "new-session", "-d", "-s", "main", "-x", "80", "-y", "24", "sleep 86400")
	s.Run("set-option", "-g", "default-shell", "/bin/sh")
	s.Run("set-option", "-g", "history-limit", "2000")
	return s
}

// Run executes a tmux command against the server and fails the test on error.
func (s *Server) Run(args ...string) string {
	s.t.Helper()
	out, err := s.Target.Run(context.Background(), args...)
	if err != nil {
		s.t.Fatalf("tmuxtest: %v", err)
	}
	return out
}

// TryRun executes a tmux command against the server and returns its error.
func (s *Server) TryRun(args ...string) (string, error) {
	return s.Target.Run(context.Background(), args...)
}

// NewWindow opens a window in session "main" running shellCmd under /bin/sh
// and returns its pane id. The window is not selected.
func (s *Server) NewWindow(shellCmd string) string {
	s.t.Helper()
	return s.Run("new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "main:", shellCmd)
}

// NewSession creates a detached session of the given size running shellCmd
// and returns its pane id.
func (s *Server) NewSession(name string, cols, rows int, shellCmd string) string {
	s.t.Helper()
	return s.Run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", name,
		"-x", itoa(cols), "-y", itoa(rows), shellCmd)
}

// Display expands a tmux format for a target pane, window or session.
func (s *Server) Display(target, format string) string {
	s.t.Helper()
	return s.Run("display-message", "-p", "-t", target, format)
}

// CaptureText returns the visible text of a pane, without escape sequences and
// without trailing blank lines.
func (s *Server) CaptureText(pane string) string {
	s.t.Helper()
	return strings.TrimRight(s.Run("capture-pane", "-p", "-t", pane), "\n")
}

// CaptureRows returns each visible row of a pane with escape sequences, every
// row captured by its own command so that it starts from default attributes.
// This is the oracle for what a frame row must contain. The commands go to
// tmux in one call: the rows are then of one instant, and a comparison that
// is repeated while it waits costs two processes instead of one per row.
func (s *Server) CaptureRows(pane string) []string {
	s.t.Helper()
	rows := atoi(s.t, s.Display(pane, "#{pane_height}"))
	args := make([]string, 0, rows*11)
	for y := range rows {
		if y > 0 {
			args = append(args, ";")
		}
		args = append(args, "capture-pane", "-p", "-e", "-N", "-t", pane, "-S", itoa(y), "-E", itoa(y))
	}
	out := strings.Split(s.Run(args...), "\n")
	if len(out) != rows {
		s.t.Fatalf("tmuxtest: capturing the %d rows of %s gave %d lines", rows, pane, len(out))
	}
	return out
}

// Eventually polls cond until it holds, failing the test after Timeout.
func (s *Server) Eventually(desc string, cond func() bool) {
	s.t.Helper()
	Eventually(s.t, desc, cond)
}

// WaitForText waits until the pane's visible text contains substr.
func (s *Server) WaitForText(pane, substr string) {
	s.t.Helper()
	var last string
	ok := poll(func() bool {
		last, _ = s.TryRun("capture-pane", "-p", "-t", pane)
		return strings.Contains(last, substr)
	})
	if !ok {
		s.t.Fatalf("tmuxtest: pane %s never showed %q; it shows:\n%s", pane, substr, last)
	}
}

// Eventually polls cond until it holds, failing the test after Timeout.
func Eventually(t testing.TB, desc string, cond func() bool) {
	t.Helper()
	if !poll(cond) {
		t.Fatalf("timed out waiting for: %s", desc)
	}
}

func poll(cond func() bool) bool {
	deadline := time.Now().Add(Timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
