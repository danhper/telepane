// Package rpcclient calls the methods of a telepane daemon's RPC session
// (docs/protocol.md): new-window, kill-pane, capture-pane, notify, install-binary
// and put-image, and gives the teleport command a connection to make its own.
package rpcclient

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	c, err := dial(ctx, o)
	if err != nil {
		return err
	}
	defer c.close()
	return c.call(method, params, result)
}

// client is one RPC connection.
type client struct {
	o    Options
	nc   net.Conn
	c    *wire.Conn
	stop func() bool
	id   uint64
	// timeout bounds each call; zero means callTimeout.
	timeout time.Duration
}

func dial(ctx context.Context, o Options) (*client, error) {
	d := net.Dialer{Timeout: dialTimeout}
	nc, err := d.DialContext(ctx, "tcp", o.Addr)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the telepane daemon at %s: %w", o.Addr, err)
	}
	cl := &client{o: o, nc: nc, c: wire.NewConn(nc)}
	// Unblocks a read when the caller gives up.
	cl.stop = context.AfterFunc(ctx, func() { _ = nc.Close() })
	_ = nc.SetDeadline(time.Now().Add(callTimeout))
	if _, err := wire.ClientHandshake(cl.c, &wire.Hello{Kind: wire.KindRPC, Host: o.Host, Version: o.Version}); err != nil {
		cl.close()
		if errors.Is(err, wire.ErrRejected) {
			return nil, fmt.Errorf("the telepane daemon at %s refused the request: %w", o.Addr, err)
		}
		return nil, fmt.Errorf("talking to the telepane daemon at %s: %w", o.Addr, err)
	}
	return cl, nil
}

func (cl *client) close() {
	cl.stop()
	cl.c.Close()
	_ = cl.nc.Close()
}

// call sends one request and waits for its answer, within the timeout.
func (cl *client) call(method string, params, result any) error {
	timeout := cl.timeout
	if timeout <= 0 {
		timeout = callTimeout
	}
	_ = cl.nc.SetDeadline(time.Now().Add(timeout))
	cl.id++
	req := &wire.Request{ID: cl.id, Method: method}
	if params != nil {
		raw, err := wire.Marshal(params)
		if err != nil {
			return err
		}
		req.Params = raw
	}
	addr := cl.o.Addr
	if err := cl.c.Write(req); err != nil {
		return fmt.Errorf("sending %s to %s: %w", method, addr, err)
	}
	for {
		m, err := cl.c.Read()
		if err != nil {
			return fmt.Errorf("waiting for %s from %s: %w", method, addr, err)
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

// PutImage uploads a PNG image to the daemon, in chunks of wire.ImageChunk
// bytes on one connection, and returns where the daemon stored it and whether
// it is on the daemon host's clipboard.
func PutImage(ctx context.Context, o Options, png []byte) (*wire.PutImageResult, error) {
	if len(png) == 0 || len(png) > wire.MaxImage {
		return nil, fmt.Errorf("image of %d bytes is not between 1 and %d bytes", len(png), wire.MaxImage)
	}
	c, err := dial(ctx, o)
	if err != nil {
		return nil, err
	}
	defer c.close()
	var res wire.PutImageResult
	for off := 0; off < len(png); off += wire.ImageChunk {
		end := min(off+wire.ImageChunk, len(png))
		p := wire.PutImageParams{Size: int64(len(png)), Offset: int64(off), Data: png[off:end]}
		res = wire.PutImageResult{}
		if err := c.call(wire.MethodPutImage, p, &res); err != nil {
			return nil, err
		}
	}
	if res.Path == "" {
		return nil, errors.New("the daemon did not say where it stored the image")
	}
	return &res, nil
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
	return CapturePaneWithOptions(ctx, o, wire.CapturePaneParams{Pane: pane, Lines: lines})
}

// CapturePaneWithOptions captures a remote pane with the given options (lines,
// ANSI escape sequences, and scrollback history).
func CapturePaneWithOptions(ctx context.Context, o Options, p wire.CapturePaneParams) ([]string, error) {
	var res wire.CapturePaneResult
	if err := Call(ctx, o, wire.MethodCapturePane, p, &res); err != nil {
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

// InstallBinaryStream uploads bin to the daemon in wire.InstallChunkSize
// chunks over a single RPC connection. onChunk, if non-nil, is called after
// each acknowledged chunk with the cumulative bytes sent and total size.
func InstallBinaryStream(ctx context.Context, o Options, bin []byte, version string, onChunk func(sent, total int)) (*wire.InstallBinaryResult, error) {
	if len(bin) == 0 {
		return nil, errors.New("empty binary")
	}
	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, err
	}
	uploadID := hex.EncodeToString(idBytes)
	sum := sha256.Sum256(bin)

	c, err := dial(ctx, o)
	if err != nil {
		return nil, err
	}
	defer c.close()

	var res wire.InstallBinaryResult
	for off := 0; off < len(bin); {
		end := min(off+wire.InstallChunkSize, len(bin))
		p := wire.InstallBinaryParams{Upload: uploadID, Offset: int64(off), Data: bin[off:end]}
		if off == 0 {
			p.Size, p.SHA256, p.Version = int64(len(bin)), sum[:], version
		}
		res = wire.InstallBinaryResult{}
		if err := c.call(wire.MethodInstallBinary, p, &res); err != nil {
			return nil, err
		}
		if onChunk != nil {
			onChunk(end, len(bin))
		}
		off = end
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

// Conn is an RPC connection that stays open for several calls, answered one
// at a time.
type Conn struct{ cl *client }

// Dial opens an RPC connection. Close it when done.
func Dial(ctx context.Context, o Options) (*Conn, error) {
	cl, err := dial(ctx, o)
	if err != nil {
		return nil, err
	}
	return &Conn{cl: cl}, nil
}

// Call sends one request and decodes the result into result, which may be
// nil. A timeout of zero means the usual 30 s; a request that makes the daemon
// run git over a large repository needs more.
func (c *Conn) Call(method string, params, result any, timeout time.Duration) error {
	c.cl.timeout = timeout
	return c.cl.call(method, params, result)
}

// Close ends the connection.
func (c *Conn) Close() { c.cl.close() }

// RemoteAddr is the address the connection reached, after name resolution.
func (c *Conn) RemoteAddr() string { return c.cl.nc.RemoteAddr().String() }
