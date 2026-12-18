package doctor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/wire"
)

// peerStepTimeout bounds each of the two steps of probing a peer: opening the
// TCP connection, then the handshake.
const peerStepTimeout = 3 * time.Second

// PeersOptions configures the peers check.
type PeersOptions struct {
	Network tailnet.Network
	// AllowTags lists Tailscale ACL tags included alongside user-owned peers.
	AllowTags []string
	// Port is the daemon port on the peers.
	Port int
	// Dial opens the TCP connection; default is a plain net.Dialer.
	Dial DialFunc
	// Timeout bounds each step of probing a peer; default 3 s.
	Timeout time.Duration
}

// Peers checks, for every online peer that the daemon would dial, that its
// daemon answers. It returns one result per peer, or a single OK result when
// there is none. Problems are warnings only: a peer being down or filtered is
// not a fault of this machine.
//
// It returns several results, so it is not a Check; the CLI appends them to
// those of Run.
func Peers(o PeersOptions) func(ctx context.Context) []Result {
	if o.Timeout <= 0 {
		o.Timeout = peerStepTimeout
	}
	if o.Dial == nil {
		d := net.Dialer{}
		o.Dial = func(ctx context.Context, a string) (net.Conn, error) { return d.DialContext(ctx, "tcp", a) }
	}
	return func(ctx context.Context) []Result {
		const name = "peers"
		self, err := o.Network.Self(ctx)
		if err == nil {
			var peers []tailnet.Peer
			if peers, err = o.Network.Peers(ctx); err == nil {
				return probePeers(ctx, o, name, onlineWithAddr(tailnet.Dialable(self, peers, o.AllowTags...)))
			}
		}
		return []Result{{name, Warn, "cannot list peers: " + err.Error(), "fix the tailscale check first"}}
	}
}

func onlineWithAddr(peers []tailnet.Peer) []tailnet.Peer {
	var out []tailnet.Peer
	for _, p := range peers {
		if p.Online && len(p.Addrs) > 0 {
			out = append(out, p)
		}
	}
	return out
}

func probePeers(ctx context.Context, o PeersOptions, name string, peers []tailnet.Peer) []Result {
	if len(peers) == 0 {
		return []Result{{Name: name, Level: OK, Message: "no online peers to reach"}}
	}
	// Each probe is bounded by two steps; the whole check by that plus slack.
	ctx, cancel := context.WithTimeout(ctx, 3*o.Timeout)
	defer cancel()
	results := make([]Result, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = probePeer(ctx, o, name, p)
		}()
	}
	wg.Wait()
	return results
}

func probePeer(ctx context.Context, o PeersOptions, name string, p tailnet.Peer) Result {
	port := strconv.Itoa(o.Port)
	var nc net.Conn
	var err error
	for _, ip := range p.Addrs {
		addr := net.JoinHostPort(ip.String(), port)
		dctx, cancel := context.WithTimeout(ctx, o.Timeout)
		nc, err = o.Dial(dctx, addr)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			return Result{name, Warn, "telepane is not running on " + p.Name, "run `telepane service install` on " + p.Name}
		case isTimeout(err):
			return Result{name, Warn, fmt.Sprintf("%s does not answer on TCP port %s", p.Name, port),
				fmt.Sprintf("if `tailscale ping %s` works, the tailnet access policy most likely does not allow that port between your devices; it must allow TCP %s between them (see the README)", p.Name, port)}
		}
		return Result{name, Warn, fmt.Sprintf("cannot reach %s: %v", p.Name, err), "check that " + p.Name + " is awake and `tailscale ping " + p.Name + "` works"}
	}
	defer nc.Close()
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()
	_ = nc.SetDeadline(time.Now().Add(o.Timeout))
	c := wire.NewConn(nc)
	defer c.Close()
	ack, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindRPC, Host: "doctor"})
	switch {
	case err == nil:
		return Result{Name: name, Level: OK, Message: p.Name + " answers (telepane " + ack.Version + ")"}
	case errors.Is(err, wire.ErrRejected):
		reason := err.Error()
		if ack != nil && ack.Error != "" {
			reason = ack.Error
		}
		return Result{name, Warn, p.Name + " rejected this host: " + reason, "check that both machines belong to the same Tailscale user, or list the login in peers.allow_users on " + p.Name}
	}
	return Result{name, Warn, fmt.Sprintf("%s accepted the connection but the handshake failed: %v", p.Name, err), "restart it with `telepane service restart` on " + p.Name}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}
