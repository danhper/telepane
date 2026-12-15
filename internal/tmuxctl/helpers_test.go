package tmuxctl_test

import (
	"context"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// attach starts a control client on session and closes it when the test ends.
func attach(t *testing.T, s *tmuxtest.Server, session string) *tmuxctl.Control {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := tmuxctl.Attach(ctx, s.Target, session)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// run executes one command and fails on any error.
func run(t *testing.T, c *tmuxctl.Control, cmd string) []string {
	t.Helper()
	res, err := c.Run(ctxT(t), cmd)
	if err != nil {
		t.Fatalf("Run(%q): %v", cmd, err)
	}
	if res[0].Err != nil {
		t.Fatalf("Run(%q): tmux: %v", cmd, res[0].Err)
	}
	return res[0].Lines
}
