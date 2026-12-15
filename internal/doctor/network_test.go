package doctor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/wire"
)

type errNet struct{ tailnet.Network }

func (errNet) Self(context.Context) (tailnet.Peer, error) {
	return tailnet.Peer{}, tailnet.ErrUnavailable
}

func staticNet() *tailnet.Static {
	return &tailnet.Static{SelfPeer: tailnet.Peer{Name: "alpha", Addrs: []netip.Addr{netip.MustParseAddr("100.64.0.1")}}}
}

func TestTailscale(t *testing.T) {
	ctx := context.Background()
	if r := Tailscale("", nil)(ctx); r.Level != Fail || r.Hint == "" {
		t.Errorf("missing binary: %+v", r)
	}
	if r := Tailscale("tailscale", errNet{})(ctx); r.Level != Fail || r.Hint == "" {
		t.Errorf("logged out: %+v", r)
	}
	r := Tailscale("tailscale", staticNet())(ctx)
	if r.Level != OK || !strings.Contains(r.Message, "alpha") || strings.Contains(r.Message, "100.64") {
		t.Errorf("ok case: %+v", r)
	}
}

func TestDaemon(t *testing.T) {
	ctx := context.Background()
	// Not running: refused connection is a warning with the hint.
	refuse := func(context.Context, string) (net.Conn, error) { return nil, errors.New("connection refused") }
	var dialed string
	r := Daemon(staticNet(), "", 29808, func(ctx context.Context, a string) (net.Conn, error) {
		dialed = a
		return refuse(ctx, a)
	})(ctx)
	if r.Level != Warn || !strings.Contains(r.Hint, "telepane service install") || dialed != "100.64.0.1:29808" {
		t.Errorf("not running: %+v (dialed %q)", r, dialed)
	}

	// Running: an in-memory server answers the handshake.
	ok := func(context.Context, string) (net.Conn, error) {
		cl, sv := net.Pipe()
		go func() {
			defer sv.Close()
			c := wire.NewConn(sv)
			defer c.Close()
			h, err := wire.ReadHello(c)
			if err != nil || h.Kind != wire.KindRPC {
				return
			}
			_ = wire.Accept(c, h, &wire.HelloAck{Host: "alpha", Version: "v9"})
			_, _ = c.Read()
		}()
		return cl, nil
	}
	if r := Daemon(staticNet(), "", 1, ok)(ctx); r.Level != OK || !strings.Contains(r.Message, "alpha") {
		t.Errorf("running: %+v", r)
	}

	// Rejected handshake: warn, not fail.
	reject := func(context.Context, string) (net.Conn, error) {
		cl, sv := net.Pipe()
		go func() {
			defer sv.Close()
			c := wire.NewConn(sv)
			defer c.Close()
			if h, err := wire.ReadHello(c); err == nil {
				_ = wire.Reject(c, &wire.HelloAck{}, "not authorized")
				_ = h
			}
		}()
		return cl, nil
	}
	if r := Daemon(staticNet(), "", 1, reject)(ctx); r.Level != Warn {
		t.Errorf("rejected: %+v", r)
	}
	// No tailnet address.
	if r := Daemon(errNet{}, "", 1, ok)(ctx); r.Level != Warn {
		t.Errorf("no self: %+v", r)
	}
	// Configured address skips Self.
	if r := Daemon(errNet{}, "127.0.0.1:5", 1, ok)(ctx); r.Level != OK {
		t.Errorf("explicit: %+v", r)
	}
}
