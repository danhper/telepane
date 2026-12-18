package doctor

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/wire"
)

func tsPeer(name, ip, os string, online bool) tailnet.Peer {
	return tailnet.Peer{Name: name, OS: os, Online: online, UserID: 1, Addrs: []netip.Addr{netip.MustParseAddr(ip)}}
}

func peersNet(peers ...tailnet.Peer) *tailnet.Static {
	return &tailnet.Static{SelfPeer: tailnet.Peer{Name: "alpha", UserID: 1}, PeerList: peers}
}

// serve runs a loopback listener that answers handshakes, or rejects them
// with reason when reason is not empty.
func serve(t *testing.T, version, reason string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { ln.Close(); <-done })
	go func() {
		defer close(done)
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			func() {
				defer nc.Close()
				_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
				c := wire.NewConn(nc)
				defer c.Close()
				h, err := wire.ReadHello(c)
				if err != nil {
					return
				}
				if reason != "" {
					_ = wire.Reject(c, &wire.HelloAck{}, reason)
					return
				}
				_ = wire.Accept(c, h, &wire.HelloAck{Host: "x", Version: version})
			}()
		}
	}()
	return ln.Addr().String()
}

func TestPeersOutcomes(t *testing.T) {
	good := serve(t, "v9", "")
	bad := serve(t, "", "not authorized")
	// A port nobody listens on: bind then close.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := ln.Addr().String()
	ln.Close()

	targets := map[string]string{"100.64.0.2": good, "100.64.0.3": bad, "100.64.0.4": refused}
	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		if port != "29808" {
			t.Errorf("dialled port %s", port)
		}
		if host == "100.64.0.5" { // filtered: no answer until the deadline
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", targets[host])
	}
	n := peersNet(
		tsPeer("bravo", "100.64.0.2", "linux", true),
		tsPeer("charlie", "100.64.0.3", "macOS", true),
		tsPeer("delta", "100.64.0.4", "", true),
		tsPeer("echo", "100.64.0.5", "linux", true),
		tsPeer("phone", "100.64.0.6", "iOS", true),
		tsPeer("sleeping", "100.64.0.7", "linux", false),
	)
	res := Peers(PeersOptions{Network: n, Port: 29808, Dial: dial, Timeout: 100 * time.Millisecond})(t.Context())
	if len(res) != 4 {
		t.Fatalf("%d results, want 4 (phone and offline peer skipped): %+v", len(res), res)
	}
	check := func(i int, level Level, msg, hint string) {
		t.Helper()
		r := res[i]
		if r.Level != level || !strings.Contains(r.Message, msg) || !strings.Contains(r.Hint, hint) {
			t.Errorf("result %d = %+v, want %v %q hint %q", i, r, level, msg, hint)
		}
	}
	check(0, OK, "bravo answers (telepane v9)", "")
	check(1, Warn, "rejected", "")
	if !strings.Contains(res[1].Message, "not authorized") {
		t.Errorf("rejection reason missing: %+v", res[1])
	}
	check(2, Warn, "telepane is not running on delta", "telepane service install")
	check(3, Warn, "echo does not answer on TCP port 29808", "tailscale ping echo")
	if !strings.Contains(res[3].Hint, "allow TCP 29808") {
		t.Errorf("policy hint missing: %q", res[3].Hint)
	}
	for _, r := range res {
		if r.Level == Fail {
			t.Errorf("peer problem must not fail: %+v", r)
		}
	}
}

func TestPeersFallbackToSecondAddr(t *testing.T) {
	good := serve(t, "v9", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := ln.Addr().String()
	ln.Close()

	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		var d net.Dialer
		if host == "100.64.0.2" {
			return d.DialContext(ctx, "tcp", refused)
		}
		return d.DialContext(ctx, "tcp", good)
	}
	p := tsPeer("dual", "100.64.0.2", "linux", true)
	p.Addrs = append(p.Addrs, netip.MustParseAddr("fd7a:115c:a1e0::2"))
	res := Peers(PeersOptions{Network: peersNet(p), Port: 29808, Dial: dial, Timeout: 100 * time.Millisecond})(t.Context())
	if len(res) != 1 || res[0].Level != OK || !strings.Contains(res[0].Message, "dual answers") {
		t.Fatalf("fallback result = %+v, want OK", res)
	}
}

func TestPeersNothingToCheck(t *testing.T) {
	n := peersNet(tsPeer("phone", "100.64.0.6", "android", true), tsPeer("sleeping", "100.64.0.7", "linux", false))
	res := Peers(PeersOptions{Network: n, Port: 1, Dial: func(context.Context, string) (net.Conn, error) {
		t.Error("dialled")
		return nil, context.Canceled
	}})(t.Context())
	if len(res) != 1 || res[0].Level != OK {
		t.Errorf("results = %+v", res)
	}
}

func TestPeersTailscaleDown(t *testing.T) {
	res := Peers(PeersOptions{Network: errNet{}, Port: 1})(t.Context())
	if len(res) != 1 || res[0].Level != Warn {
		t.Errorf("results = %+v", res)
	}
}

func TestPeersSilentPeerTimesOutInHandshake(t *testing.T) {
	// A peer that accepts and never answers must not hold the check.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conns := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			conns <- c
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}
	res := Peers(PeersOptions{Network: peersNet(tsPeer("bravo", "100.64.0.2", "linux", true)), Port: p, Dial: dial, Timeout: 100 * time.Millisecond})(t.Context())
	select {
	case c := <-conns:
		c.Close()
	default:
	}
	if len(res) != 1 || res[0].Level != Warn || !strings.Contains(res[0].Message, "handshake") {
		t.Errorf("results = %+v", res)
	}
}
