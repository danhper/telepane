package doctor

import (
	"context"
	"net"
	"strconv"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/wire"
)

// Tailscale checks that the tailscale binary was found and that this node is
// logged in. binary is what tailnet.FindBinary returned. Only the node name is
// shown, not addresses.
func Tailscale(binary string, n tailnet.Network) Check {
	return func(ctx context.Context) Result {
		const name = "tailscale"
		if binary == "" || n == nil {
			return Result{name, Fail, "tailscale not found", "install Tailscale from https://tailscale.com/download and run `tailscale up`"}
		}
		self, err := n.Self(ctx)
		if err != nil {
			return Result{name, Fail, err.Error(), "start Tailscale and log in with `tailscale up`"}
		}
		return Result{Name: name, Level: OK, Message: "connected as node " + self.Name}
	}
}

// DialFunc opens a TCP connection for the daemon check.
type DialFunc func(ctx context.Context, addr string) (net.Conn, error)

// Daemon checks that a telepane daemon answers on this host's tailnet address.
// listenAddr overrides the address when the config sets one. A daemon that is
// not running is only a warning: it can be started later.
func Daemon(n tailnet.Network, listenAddr string, port int, dial DialFunc) Check {
	return func(ctx context.Context) Result {
		const name = "daemon"
		const hint = "run `telepane service install`"
		addr := listenAddr
		if addr == "" {
			self, err := n.Self(ctx)
			if err != nil {
				return Result{name, Warn, "cannot find this host's tailnet address: " + err.Error(), "fix the tailscale check first"}
			}
			host := ""
			for _, a := range self.Addrs {
				if a.Is4() {
					host = a.String()
					break
				}
			}
			if host == "" {
				return Result{name, Warn, "this host has no tailnet IPv4 address", "fix the tailscale check first"}
			}
			addr = net.JoinHostPort(host, strconv.Itoa(port))
		}
		if dial == nil {
			d := net.Dialer{}
			dial = func(ctx context.Context, a string) (net.Conn, error) { return d.DialContext(ctx, "tcp", a) }
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		nc, err := dial(ctx, addr)
		if err != nil {
			return Result{name, Warn, "not running (" + err.Error() + ")", hint}
		}
		defer nc.Close()
		_ = nc.SetDeadline(time.Now().Add(3 * time.Second))
		c := wire.NewConn(nc)
		defer c.Close()
		ack, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindRPC, Host: "doctor"})
		if err != nil {
			return Result{name, Warn, "listening, but the handshake failed: " + err.Error(), "restart it with `telepane service restart`"}
		}
		return Result{Name: name, Level: OK, Message: "answering as " + ack.Host + " (telepane " + ack.Version + ")"}
	}
}
