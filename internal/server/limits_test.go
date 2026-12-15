package server

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// countingNetwork counts WhoIs calls and can hold them until gate is closed.
type countingNetwork struct {
	*tailnet.Static
	calls   atomic.Int32
	gate    chan struct{}
	started chan struct{}
	once    sync.Once
}

func (n *countingNetwork) WhoIs(ctx context.Context, remote netip.AddrPort) (tailnet.Identity, error) {
	n.calls.Add(1)
	if n.started != nil {
		n.once.Do(func() { close(n.started) })
	}
	if n.gate != nil {
		select {
		case <-n.gate:
		case <-ctx.Done():
			return tailnet.Identity{}, ctx.Err()
		}
	}
	return n.Static.WhoIs(ctx, remote)
}

// closedPromptly reports whether the server closes nc without being asked
// anything: the Read returns an error well before the hello timeout.
func closedPromptly(t *testing.T, nc net.Conn) bool {
	t.Helper()
	_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err := nc.Read(make([]byte, 1))
	if err == nil {
		return false
	}
	ne, ok := err.(net.Error)
	return !ok || !ne.Timeout()
}

// stillOpen reports whether nc has not been closed by the server: a short read
// times out.
func stillOpen(nc net.Conn) bool {
	_ = nc.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	_, err := nc.Read(make([]byte, 1))
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}

func TestConnectionCaps(t *testing.T) {
	setVar(t, &maxConns, 4)
	setVar(t, &maxConnsPerAddr, 2)
	setVar(t, &helloTimeout, 30*time.Second)
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	addr := r.Addr().String()

	// Two connections from one address are fine, the third is dropped
	// without a word.
	a1, _ := dial(t, addr)
	a2, _ := dial(t, addr)
	a3, _ := dial(t, addr)
	if !closedPromptly(t, a3) {
		t.Fatal("third connection from one address was kept")
	}
	if !stillOpen(a1) || !stillOpen(a2) {
		t.Fatal("connections under the cap were closed")
	}

	// Another address has its own allowance, up to the overall cap.
	dialFrom := func(from string) net.Conn {
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}
		nc, err := d.Dial("tcp", addr)
		if err != nil {
			t.Skipf("cannot dial from %s: %v", from, err)
		}
		t.Cleanup(func() { nc.Close() })
		return nc
	}
	b1, b2 := dialFrom("127.0.0.2"), dialFrom("127.0.0.2")
	if !stillOpen(b1) || !stillOpen(b2) {
		t.Fatal("a second address was refused below the overall cap")
	}
	c1 := dialFrom("127.0.0.3")
	if !closedPromptly(t, c1) {
		t.Fatal("connection over the overall cap was kept")
	}

	// Closing frees the slot.
	a1.Close()
	tmuxtest.Eventually(t, "a slot to free up", func() bool {
		nc, err := net.Dial("tcp", addr)
		if err != nil {
			return false
		}
		defer nc.Close()
		return stillOpen(nc)
	})
}

func TestAuthorisationCap(t *testing.T) {
	setVar(t, &maxAuthorizing, 2)
	setVar(t, &maxConnsPerAddr, 100)
	n := &countingNetwork{Static: testNetwork(), gate: make(chan struct{}), started: make(chan struct{})}
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, Network: n})
	addr := r.Addr().String()

	// Lookups are held up: two connections use the slots, the others are
	// dropped without work.
	var held []net.Conn
	for range 2 {
		nc, _ := dial(t, addr)
		held = append(held, nc)
	}
	<-n.started
	tmuxtest.Eventually(t, "two connections to be authorising", func() bool {
		r.lim.mu.Lock()
		defer r.lim.mu.Unlock()
		return r.lim.authorizing == 2
	})
	for range 3 {
		nc, _ := dial(t, addr)
		if !closedPromptly(t, nc) {
			t.Fatal("connection over the authorisation cap was kept")
		}
	}
	close(n.gate)
	for _, nc := range held {
		_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
		c := wire.NewConn(nc)
		if _, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindRPC}); err != nil {
			t.Fatalf("held connection: %v", err)
		}
	}
}

func TestIdentityLookupsAreSharedInABurst(t *testing.T) {
	n := &countingNetwork{Static: testNetwork(), gate: make(chan struct{}), started: make(chan struct{})}
	setVar(t, &maxAuthorizing, 50)
	setVar(t, &maxConnsPerAddr, 50)
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, Network: n})
	addr := r.Addr().String()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := handshake(t, addr, wire.KindRPC); err != nil {
				t.Errorf("handshake: %v", err)
			}
		}()
	}
	<-n.started
	tmuxtest.Eventually(t, "the burst to be waiting", func() bool {
		r.lim.mu.Lock()
		defer r.lim.mu.Unlock()
		return r.lim.authorizing == 10
	})
	close(n.gate)
	wg.Wait()
	if got := n.calls.Load(); got != 1 {
		t.Errorf("%d lookups for a burst from one address, want 1", got)
	}
}

// stuckReader opens a session of kind and then floods it with Pings without
// ever reading the Pongs, so the daemon's writes fill the socket buffers.
func stuckReader(t *testing.T, addr, kind string) {
	t.Helper()
	d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) {
			_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 2048)
		})
	}}
	nc, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c := wire.NewConn(nc)
	_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := wire.ClientHandshake(c, &wire.Hello{Kind: kind, Host: "bravo"}); err != nil {
		t.Fatal(err)
	}
	_ = nc.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := int64(0); ; i++ {
			if c.Write(&wire.Ping{T: i}) != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { nc.Close(); <-done })
}

func TestStuckReaderEndsTheSession(t *testing.T) {
	for _, kind := range []string{wire.KindRPC, wire.KindFleet} {
		t.Run(kind, func(t *testing.T) {
			setVar(t, &writeTimeout, 300*time.Millisecond)
			// A small send buffer on the daemon's side, so that its writes
			// block after a few kilobytes whatever the system's defaults and
			// buffer autotuning are. Without it the test depends on how fast
			// the peer can fill megabytes of buffer.
			setVar(t, &listenControl, func(_, _ string, rc syscall.RawConn) error {
				return rc.Control(func(fd uintptr) {
					_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF, 4096)
				})
			})
			srv := tmuxtest.Start(t)
			r := start(t, Options{Target: srv.Target, NoAuth: true})
			stuckReader(t, r.Addr().String(), kind)

			handlersDone := make(chan struct{})
			go func() { r.wg.Wait(); close(handlersDone) }()
			select {
			case <-handlersDone:
			case <-time.After(20 * time.Second):
				t.Fatal("the session of a peer that stopped reading did not end")
			}
			begin := time.Now()
			r.stop(t)
			if d := time.Since(begin); d > 3*time.Second {
				t.Errorf("shutdown took %v", d)
			}
		})
	}
}
