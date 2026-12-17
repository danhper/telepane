package cli

import (
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/notify"
	"github.com/danhper/telepane/internal/server"
	"github.com/danhper/telepane/internal/tmuxtest"
)

type captureSender struct {
	mu  sync.Mutex
	got []notify.Notification
}

func (c *captureSender) Send(_ context.Context, n notify.Notification) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, n)
	return nil
}

func (c *captureSender) shown() []notify.Notification {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]notify.Notification(nil), c.got...)
}

func startNotifyDaemon(t *testing.T, sender notify.Sender) string {
	t.Helper()
	cfg := config.Default()
	cfg.Peers.Discover = false
	srv, err := server.New(server.Options{
		Config: cfg, Target: tmuxtest.Start(t).Target, NoAuth: true, ListenAddr: "127.0.0.1:0",
		RuntimeDir: t.TempDir(), Version: "v-test", Host: "alpha", Sender: sender,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	})
	select {
	case <-srv.Ready():
	case err := <-done:
		t.Fatalf("daemon stopped: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon not ready")
	}
	return srv.Addr().String()
}

func TestNotifyCommandDelivers(t *testing.T) {
	sender := &captureSender{}
	addr := startNotifyDaemon(t, sender)
	t.Setenv(config.EnvConfig, os.DevNull)
	t.Setenv("TMUX_PANE", "%4")

	if _, err := run(t, "notify", "--addr", addr, "--title", "Claude", "needs your permission"); err != nil {
		t.Fatal(err)
	}
	got := sender.shown()
	if len(got) != 1 || got[0].Title != "Claude" || got[0].Body != "needs your permission" || got[0].Pane != "%4" {
		t.Fatalf("shown %+v", got)
	}

	// --pane wins over $TMUX_PANE, and a bare number is a pane id.
	if _, err := run(t, "notify", "--addr", addr, "--local", "--key", "k", "--pane", "9", "--title", "two"); err != nil {
		t.Fatal(err)
	}
	if got := sender.shown(); len(got) != 2 || got[1].Pane != "%9" {
		t.Fatalf("shown %+v", got)
	}
}

func TestNotifyCommandErrors(t *testing.T) {
	t.Setenv(config.EnvConfig, os.DevNull)
	if _, err := run(t, "notify", "body only"); err == nil {
		t.Error("accepted a notification without a title")
	}

	// Nothing listens: a hook must learn that at once, to use its own notifier.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	start := time.Now()
	if _, err := run(t, "notify", "--addr", addr, "--title", "x"); err == nil {
		t.Error("no error although no daemon runs")
	}
	if d := time.Since(start); d > notifyTimeout {
		t.Errorf("took %s", d)
	}
}
