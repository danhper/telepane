// Package rpcclient calls the methods of a telepane daemon's RPC session
// (docs/protocol.md): new-window, kill-pane, capture-pane and notify.
package rpcclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

const (
	dialTimeout = 5 * time.Second
	// callTimeout bounds handshake and answer together, so that a daemon that
	// accepts and then goes quiet cannot hang a command.
	callTimeout = 30 * time.Second
)

// Options say where to call and how to introduce ourselves.
type Options struct {
	// Addr is the daemon's HOST:PORT.
	Addr string
	// Host is this machine's name, sent in the Hello.
	Host    string
	Version string
}

// RemoteError is a failure the daemon reported for a request.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return e.Msg }

// Call sends one request on a new connection and decodes the result into
// result, which may be nil for methods without one.
func Call(ctx context.Context, o Options, method string, params, result any) error {
	d := net.Dialer{Timeout: dialTimeout}
	nc, err := d.DialContext(ctx, "tcp", o.Addr)
	if err != nil {
		return fmt.Errorf("cannot reach the telepane daemon at %s: %w", o.Addr, err)
	}
	defer nc.Close()
	// Unblocks a read when the caller gives up.
	defer context.AfterFunc(ctx, func() { _ = nc.Close() })()
	_ = nc.SetDeadline(time.Now().Add(callTimeout))

	c := wire.NewConn(nc)
	defer c.Close()
	if _, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindRPC, Host: o.Host, Version: o.Version}); err != nil {
		if errors.Is(err, wire.ErrRejected) {
			return fmt.Errorf("the telepane daemon at %s refused the request: %w", o.Addr, err)
		}
		return fmt.Errorf("talking to the telepane daemon at %s: %w", o.Addr, err)
	}

	req := &wire.Request{ID: 1, Method: method}
	if params != nil {
		raw, err := wire.Marshal(params)
		if err != nil {
			return err
		}
		req.Params = raw
	}
	if err := c.Write(req); err != nil {
		return fmt.Errorf("sending %s to %s: %w", method, o.Addr, err)
	}
	for {
		m, err := c.Read()
		if err != nil {
			return fmt.Errorf("waiting for %s from %s: %w", method, o.Addr, err)
		}
		resp, ok := m.(*wire.Response)
		if !ok || resp.ID != req.ID {
			continue
		}
		if !resp.OK {
			return &RemoteError{Msg: resp.Error}
		}
		if result != nil {
			if err := wire.Unmarshal(resp.Result, result); err != nil {
				return fmt.Errorf("bad %s result: %w", method, err)
			}
		}
		return nil
	}
}

// NewWindow creates a window on the daemon's tmux server.
func NewWindow(ctx context.Context, o Options, p wire.NewWindowParams) (*wire.NewWindowResult, error) {
	var res wire.NewWindowResult
	if err := Call(ctx, o, wire.MethodNewWindow, p, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// CapturePane returns the last lines rows (all of them when lines is zero) that
// a pane on the daemon's tmux server shows, as plain text.
func CapturePane(ctx context.Context, o Options, pane string, lines int) ([]string, error) {
	var res wire.CapturePaneResult
	if err := Call(ctx, o, wire.MethodCapturePane, wire.CapturePaneParams{Pane: pane, Lines: lines}, &res); err != nil {
		return nil, err
	}
	return res.Rows, nil
}

// KillPane kills a pane on the daemon's tmux server.
func KillPane(ctx context.Context, o Options, pane string) error {
	return Call(ctx, o, wire.MethodKillPane, wire.PaneRef{Pane: pane}, nil)
}

// InstallBinary sends one chunk of a binary upload (see
// wire.InstallBinaryParams).
func InstallBinary(ctx context.Context, o Options, p wire.InstallBinaryParams) (*wire.InstallBinaryResult, error) {
	var res wire.InstallBinaryResult
	if err := Call(ctx, o, wire.MethodInstallBinary, p, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// Notify raises a notification through the daemon.
func Notify(ctx context.Context, o Options, p wire.NotifyParams) (*wire.NotifyResult, error) {
	var res wire.NotifyResult
	if err := Call(ctx, o, wire.MethodNotify, p, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// IsUnknownMethod reports whether err says that the daemon is too old to know
// the method it was asked to run.
func IsUnknownMethod(err error) bool {
	var re *RemoteError
	return errors.As(err, &re) && strings.HasPrefix(re.Msg, "unknown method")
}
