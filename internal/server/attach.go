package server

import (
	"context"
	"errors"
	"log/slog"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/wire"
)

// AttachOptions is what an attach session needs from the daemon.
type AttachOptions struct {
	Target tmuxctl.Target
	// Host, Version and TmuxVersion are reported in the HelloAck.
	Host        string
	Version     string
	TmuxVersion string
	// Owner identifies this daemon instance in window pins, so that a later
	// instance can release pins this one left behind.
	Owner  string
	Logger *slog.Logger
}

// ServeAttach runs one attach session on conn, whose Hello has already been
// read. It checks the pane, completes the handshake with wire.Accept or
// wire.Reject, and returns when the viewer disconnects, the pane goes away or
// ctx ends.
//
// It does not close the connection. The caller must close the underlying
// connection once ServeAttach returns, and when ctx ends: goroutines that are
// blocked reading or writing it only exit then.
func ServeAttach(ctx context.Context, conn *wire.Conn, hello *wire.Hello, o AttachOptions) error {
	return errors.New("server: attach is not implemented yet")
}
