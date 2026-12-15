package server

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// testNetwork has this daemon's user (id 1) at 127.0.0.1 and another user at
// 127.0.0.2, which also reaches the loopback listener on Linux.
func testNetwork() *tailnet.Static {
	return &tailnet.Static{
		SelfPeer: tailnet.Peer{Name: "alpha", UserID: 1, Addrs: []netip.Addr{netip.MustParseAddr("100.64.0.1")}},
		Identities: map[netip.Addr]tailnet.Identity{
			netip.MustParseAddr("127.0.0.1"): {Node: "bravo", Login: "me@example.com", UserID: 1},
			netip.MustParseAddr("127.0.0.2"): {Node: "charlie", Login: "other@example.com", UserID: 2},
		},
	}
}

type running struct {
	*Server
	cancel context.CancelFunc
	done   chan error
	dir    string
	once   sync.Once
}

func (r *running) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	r.once.Do(func() {
		select {
		case err := <-r.done:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
}

func start(t *testing.T, o Options) *running {
	t.Helper()
	if o.Config == nil {
		cfg := config.Default()
		cfg.Peers.Discover = false
		o.Config = cfg
	}
	if o.ListenAddr == "" {
		o.ListenAddr = "127.0.0.1:0"
	}
	if o.RuntimeDir == "" {
		o.RuntimeDir = t.TempDir()
	}
	o.Version = "v-test"
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{Server: s, cancel: cancel, done: make(chan error, 1), dir: o.RuntimeDir}
	go func() { r.done <- s.Run(ctx) }()
	select {
	case <-s.Ready():
	case err := <-r.done:
		t.Fatalf("Run ended early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("server never became ready")
	}
	t.Cleanup(func() { r.stop(t) })
	return r
}

func dial(t *testing.T, addr string) (net.Conn, *wire.Conn) {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	_ = nc.SetDeadline(time.Now().Add(15 * time.Second))
	return nc, wire.NewConn(nc)
}

func handshake(t *testing.T, addr, kind string) (*wire.Conn, *wire.HelloAck, error) {
	t.Helper()
	_, c := dial(t, addr)
	ack, err := wire.ClientHandshake(c, &wire.Hello{Kind: kind, Host: "bravo", Version: "v"})
	return c, ack, err
}

func TestNoAuthNeedsLoopback(t *testing.T) {
	for _, addr := range []string{"", "100.64.0.1:1", "0.0.0.0:1", "example.com:1", "nonsense"} {
		_, err := New(Options{NoAuth: true, ListenAddr: addr, RuntimeDir: t.TempDir()})
		if err == nil {
			t.Errorf("New accepted no-auth on %q", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0", "localhost:0"} {
		if _, err := New(Options{NoAuth: true, ListenAddr: addr, RuntimeDir: t.TempDir()}); err != nil {
			t.Errorf("New refused no-auth on %q: %v", addr, err)
		}
	}
	if _, err := New(Options{ListenAddr: "127.0.0.1:0", RuntimeDir: t.TempDir()}); err == nil {
		t.Error("New accepted a nil Network with auth on")
	}
}

func TestAuthorization(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, Network: testNetwork()})
	addr := r.Addr().String()

	// The daemon's own user is accepted, and the HelloAck names the host.
	_, ack, err := handshake(t, addr, wire.KindRPC)
	if err != nil {
		t.Fatalf("own user: %v", err)
	}
	if ack.Host != "alpha" || ack.Version != "v-test" || ack.TmuxVersion == "" {
		t.Errorf("ack = %+v", ack)
	}

	// Another user is not.
	_, _, err = handshake2(t, addr, "127.0.0.2")
	if err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Errorf("other user: err = %v, want not authorized", err)
	}
	// An address that is not on the tailnet is not either.
	_, _, err = handshake2(t, addr, "127.0.0.3")
	if err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Errorf("unknown address: err = %v, want not authorized", err)
	}
	// The reason stays on the daemon.
	if err != nil && strings.Contains(err.Error(), "tailnet:") {
		t.Errorf("rejection leaks detail: %v", err)
	}
	r.stop(t)
}

// handshake2 dials from a given local address.
func handshake2(t *testing.T, addr, from string) (*wire.Conn, *wire.HelloAck, error) {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}
	nc, err := d.Dial("tcp", addr)
	if err != nil {
		t.Skipf("cannot dial from %s: %v", from, err)
	}
	t.Cleanup(func() { nc.Close() })
	_ = nc.SetDeadline(time.Now().Add(15 * time.Second))
	c := wire.NewConn(nc)
	ack, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindRPC})
	return c, ack, err
}

func TestAllowUsers(t *testing.T) {
	srv := tmuxtest.Start(t)
	cfg := config.Default()
	cfg.Peers.Discover = false
	cfg.Peers.AllowUsers = []string{"other@example.com"}
	r := start(t, Options{Target: srv.Target, Network: testNetwork(), Config: cfg})
	if _, _, err := handshake2(t, r.Addr().String(), "127.0.0.2"); err != nil {
		t.Errorf("allowed login refused: %v", err)
	}
}

func TestFleetThroughListener(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewWindow("sleep 600")
	r := start(t, Options{Target: srv.Target, NoAuth: true})

	cache := &fleet.Cache{Dir: t.TempDir()}
	sub := fleet.NewSubscriber(fleet.SubscriberOptions{Host: "alpha", Addr: r.Addr().String(), Self: "bravo", Version: "v", Cache: cache})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = sub.Run(ctx) }()
	defer func() { cancel(); <-done }()

	tmuxtest.Eventually(t, "inventory with the new pane", func() bool {
		hosts, _ := cache.ReadHosts()
		for _, h := range hosts {
			if h.Host == "alpha" && h.Connected {
				for _, p := range h.Panes {
					if p.ID == pane {
						return true
					}
				}
			}
		}
		return false
	})
}

func TestAttachDispatch(t *testing.T) {
	var got atomic.Pointer[wire.Hello]
	var opts atomic.Pointer[AttachOptions]
	old := serveAttach
	serveAttach = func(ctx context.Context, c *wire.Conn, h *wire.Hello, o AttachOptions) error {
		got.Store(h)
		opts.Store(&o)
		return wire.Accept(c, h, &wire.HelloAck{Host: o.Host})
	}
	t.Cleanup(func() { serveAttach = old })

	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	_, c := dial(t, r.Addr().String())
	_, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindAttach, Attach: &wire.AttachParams{Pane: "%3", Cols: 80, Rows: 24}})
	if err != nil {
		t.Fatal(err)
	}
	h := got.Load()
	if h == nil || h.Attach == nil || h.Attach.Pane != "%3" {
		t.Fatalf("serveAttach got %+v", h)
	}
	o := opts.Load()
	if o.Owner == "" || o.Host != ShortHostname() || o.Target != srv.Target || o.TmuxVersion == "" {
		t.Errorf("attach options = %+v", o)
	}
}

func TestRejectWrongProtoAndKind(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	addr := r.Addr().String()

	_, c := dial(t, addr)
	if err := c.Write(&wire.Hello{Proto: 99, Kind: wire.KindRPC}); err != nil {
		t.Fatal(err)
	}
	m, err := c.Read()
	if err != nil {
		t.Fatal(err)
	}
	if ack := m.(*wire.HelloAck); ack.OK || ack.Error == "" {
		t.Errorf("wrong proto accepted: %+v", ack)
	}

	_, _, err = handshake(t, addr, "bogus")
	if err == nil || !strings.Contains(err.Error(), "unknown session kind") {
		t.Errorf("unknown kind: err = %v", err)
	}
}

func TestSilentClientDropped(t *testing.T) {
	old := helloTimeout
	helloTimeout = 200 * time.Millisecond
	t.Cleanup(func() { helloTimeout = old })

	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	nc, err := net.Dial("tcp", r.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	begin := time.Now()
	buf := make([]byte, 1)
	if _, err := nc.Read(buf); err == nil {
		t.Fatal("read data from a silent connection")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("connection still open after %v", time.Since(begin))
	}
}

func TestShutdownAndSweep(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewWindow("sleep 600")
	win := srv.Display(pane, "#{window_id}")
	foreign := `{"owner":"1-1","window":"` + win + `","pane":"` + pane + `","layout":"","was_zoomed":false,"active":"` + pane + `"}`
	srv.Run("set-option", "-w", "-t", win, "@telepane_pin", foreign)

	r := start(t, Options{Target: srv.Target, NoAuth: true})
	if v, _ := srv.TryRun("show-options", "-wqv", "-t", win, "@telepane_pin"); strings.TrimSpace(v) != "" {
		t.Errorf("foreign pin still set: %q", v)
	}

	// Open sessions of every kind, then stop.
	var conns []*wire.Conn
	for _, kind := range []string{wire.KindRPC, wire.KindFleet} {
		c, _, err := handshake(t, r.Addr().String(), kind)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	_, _ = dial(t, r.Addr().String()) // one that never says hello
	begin := time.Now()
	r.stop(t)
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("shutdown took %v", d)
	}
	for _, c := range conns {
		for {
			if _, err := c.Read(); err != nil {
				break
			}
		}
	}
}

func TestMissingTmux(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{Target: tmuxctl.Target{Binary: filepath.Join(dir, "nope"), SocketPath: filepath.Join(dir, "s")}, NoAuth: true, ListenAddr: "127.0.0.1:0", RuntimeDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tmux") {
		t.Errorf("err = %v", err)
	}
}

func TestUnsupportedTmux(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "tmux")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho 'tmux 2.9'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := New(Options{Target: tmuxctl.Target{Binary: fake, SocketPath: filepath.Join(dir, "s")}, NoAuth: true, ListenAddr: "127.0.0.1:0", RuntimeDir: dir})
	err := s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "2.9") || !strings.Contains(err.Error(), "3.8") {
		t.Errorf("err = %v", err)
	}
}

// failingNet fails Self until ok is set.
type failingNet struct {
	tailnet.Network
	fails atomic.Int32
}

func (f *failingNet) Self(ctx context.Context) (tailnet.Peer, error) {
	if f.fails.Add(-1) >= 0 {
		return tailnet.Peer{}, tailnet.ErrUnavailable
	}
	return f.Network.Self(ctx)
}

func TestWaitsForTailscale(t *testing.T) {
	old := retryEvery
	retryEvery = 20 * time.Millisecond
	t.Cleanup(func() { retryEvery = old })
	n := &failingNet{Network: testNetwork()}
	n.fails.Store(3)
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, Network: n})
	if _, _, err := handshake(t, r.Addr().String(), wire.KindRPC); err != nil {
		t.Fatal(err)
	}
}

func TestStopWhileWaitingForTailscale(t *testing.T) {
	old := retryEvery
	retryEvery = 20 * time.Millisecond
	t.Cleanup(func() { retryEvery = old })
	n := &failingNet{Network: testNetwork()}
	n.fails.Store(1 << 30)
	srv := tmuxtest.Start(t)
	s, _ := New(Options{Target: srv.Target, Network: n, ListenAddr: "127.0.0.1:0", RuntimeDir: t.TempDir()})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Errorf("Run = %v", err)
	}
}
