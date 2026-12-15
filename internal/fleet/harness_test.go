package fleet

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// testServer stands in for the daemon's accept loop: it handshakes fleet
// connections on a loopback listener and hands them to Publisher.Serve.
type testServer struct {
	t    *testing.T
	pub  *Publisher
	addr string

	ctx    context.Context
	cancel context.CancelFunc
	ln     net.Listener
	wg     sync.WaitGroup

	mu    sync.Mutex
	conns []net.Conn
	once  sync.Once
}

// startServer listens on addr ("" picks a free loopback port).
func startServer(t *testing.T, pub *Publisher, addr string) *testServer {
	t.Helper()
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &testServer{t: t, pub: pub, addr: ln.Addr().String(), ctx: ctx, cancel: cancel, ln: ln}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.stop)
	return s
}

func (s *testServer) acceptLoop() {
	defer s.wg.Done()
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, nc)
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer nc.Close()
			c := wire.NewConn(nc)
			defer c.Close()
			h, err := wire.ReadHello(c)
			if err != nil || h.Kind != wire.KindFleet {
				return
			}
			if err := wire.Accept(c, h, &wire.HelloAck{Host: s.pub.o.Host, Version: "test", TmuxVersion: "3.8"}); err != nil {
				return
			}
			_ = s.pub.Serve(s.ctx, c)
		}()
	}
}

// stop closes the listener and every connection, and waits for the handlers.
func (s *testServer) stop() {
	s.once.Do(func() {
		s.cancel()
		s.ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
}

// runPublisher starts p and returns once Run has returned after cleanup.
func runPublisher(t *testing.T, p *Publisher) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// noTmux is a target whose server never runs: an explicit socket nobody
// listens on, so no test can reach the user's real server.
func noTmux(t *testing.T) tmuxctl.Target {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return tmuxctl.Target{SocketPath: filepath.Join(dir, "none")}
}

func newTestPublisher(t *testing.T, target tmuxctl.Target, mirrors ...config.Mirror) *Publisher {
	t.Helper()
	p := NewPublisher(PublisherOptions{
		Host: "alpha", Version: "v-test", Target: target, Mirrors: mirrors,
		Interval: 20 * time.Millisecond,
	})
	p.rescan = 100 * time.Millisecond
	return p
}

// runSubscriber runs a subscriber for peer "alpha" at addr with short timers
// and stops it at the end of the test.
func runSubscriber(t *testing.T, cache *Cache, addr string) *Subscriber {
	t.Helper()
	s := NewSubscriber(SubscriberOptions{Host: "alpha", Addr: addr, Self: "bravo", Version: "v-test", Cache: cache})
	s.backoffMin, s.backoffMax = 20*time.Millisecond, 100*time.Millisecond
	s.pingEvery, s.deadAfter = 100*time.Millisecond, time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return s
}

func waitHost(t *testing.T, c *Cache, desc string, cond func(h HostFile) bool) HostFile {
	t.Helper()
	var last HostFile
	tmuxtest.Eventually(t, desc, func() bool {
		hosts, _ := c.ReadHosts()
		for _, h := range hosts {
			if h.Host == "alpha" {
				last = h
				return cond(h)
			}
		}
		return false
	})
	return last
}

func hasPane(h HostFile, id string) bool {
	for _, p := range h.Panes {
		if p.ID == id {
			return true
		}
	}
	return false
}

func mirrorPath(c *Cache, parts ...string) string {
	return filepath.Join(append([]string{c.Dir, "mirror", "alpha"}, parts...)...)
}

func fileEquals(path, want string) bool {
	data, err := os.ReadFile(path)
	return err == nil && string(data) == want
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func dialLoopback(t *testing.T, addr string) net.Conn {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	return nc
}
