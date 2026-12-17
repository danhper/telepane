package server

import (
	"context"
	"sync"
	"testing"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/notify"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

type fakeSender struct {
	mu  sync.Mutex
	got []notify.Notification
}

func (f *fakeSender) Send(_ context.Context, n notify.Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, n)
	return nil
}

func (f *fakeSender) shown() []notify.Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]notify.Notification(nil), f.got...)
}

func (r *running) notify(t *testing.T, p wire.NotifyParams) (*wire.NotifyResult, *wire.Response) {
	t.Helper()
	resp := newRPC(t, r).call(wire.MethodNotify, p)
	if !resp.OK {
		return nil, resp
	}
	var res wire.NotifyResult
	if err := wire.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	return &res, resp
}

// Two daemons on loopback, each with its own tmux server. The user sits at
// bravo, so a notification raised on alpha is shown by bravo, once.
func TestNotifyRoutedToTheActiveHost(t *testing.T) {
	alphaTmux, bravoTmux := tmuxtest.Start(t), tmuxtest.Start(t)
	bravoTmux.AttachClient("main", 80, 24)

	bravoSender, alphaSender := &fakeSender{}, &fakeSender{}
	bravo := start(t, Options{Target: bravoTmux.Target, NoAuth: true, Host: "bravo", Sender: bravoSender})

	cfg := config.Default()
	cfg.Peers.Discover = false
	cfg.Peers.Hosts = []string{bravo.Addr().String()}
	alpha := start(t, Options{Config: cfg, Target: alphaTmux.Target, NoAuth: true, Host: "alpha", Sender: alphaSender})

	cache := &fleet.Cache{Dir: alpha.dir}
	tmuxtest.Eventually(t, "alpha to learn that bravo is in use", func() bool {
		hosts, _ := cache.ReadHosts()
		return len(hosts) == 1 && hosts[0].Connected && hosts[0].ActiveAt != 0
	})

	res, resp := alpha.notify(t, wire.NotifyParams{Title: "needs permission", Body: "run rm?", Pane: "%7", Key: "k1", Route: true})
	if res == nil {
		t.Fatalf("notify: %s", resp.Error)
	}
	if res.Status != wire.NotifyDelivered || res.Host != "bravo" {
		t.Fatalf("result = %+v", res)
	}
	got := bravoSender.shown()
	if len(got) != 1 || got[0].Title != "alpha: needs permission" || got[0].Body != "run rm?" {
		t.Fatalf("bravo showed %+v", got)
	}
	if n := alphaSender.shown(); len(n) != 0 {
		t.Fatalf("alpha showed %+v too", n)
	}

	// The same key again is dropped by the router, so nothing is shown twice.
	if res, _ := alpha.notify(t, wire.NotifyParams{Title: "needs permission", Pane: "%7", Key: "k1", Route: true}); res == nil || res.Status != wire.NotifyDuplicate {
		t.Fatalf("repeat result = %+v", res)
	}
	if len(bravoSender.shown()) != 1 || len(alphaSender.shown()) != 0 {
		t.Fatal("a repeated key was shown again")
	}

	// Without Route the receiving daemon shows it itself.
	if res, _ := alpha.notify(t, wire.NotifyParams{Title: "local", Key: "k2"}); res == nil || res.Host != "alpha" {
		t.Fatalf("unrouted result = %+v", res)
	}
	if got := alphaSender.shown(); len(got) != 1 || got[0].Title != "local" {
		t.Fatalf("alpha showed %+v", got)
	}

	// When bravo goes away, alpha shows it itself.
	bravo.stop(t)
	tmuxtest.Eventually(t, "alpha to see bravo leave", func() bool {
		hosts, _ := cache.ReadHosts()
		return len(hosts) == 1 && !hosts[0].Connected
	})
	if res, _ := alpha.notify(t, wire.NotifyParams{Title: "after", Key: "k3", Route: true}); res == nil || res.Host != "alpha" {
		t.Fatalf("fallback result = %+v", res)
	}
	if len(bravoSender.shown()) != 1 {
		t.Error("bravo showed one after it stopped")
	}
}

// A daemon nobody is using keeps notifications where they were raised.
func TestNotifyStaysLocalWhenNobodyIsAttached(t *testing.T) {
	sender := &fakeSender{}
	r := start(t, Options{Target: tmuxtest.Start(t).Target, NoAuth: true, Host: "alpha", Sender: sender})
	res, resp := r.notify(t, wire.NotifyParams{Title: "x", Route: true})
	if res == nil || res.Host != "alpha" || len(sender.shown()) != 1 {
		t.Fatalf("%+v %+v %v", res, resp, sender.shown())
	}
}

func TestNotifyRejectsEmpty(t *testing.T) {
	r := start(t, Options{Target: tmuxtest.Start(t).Target, NoAuth: true, Sender: &fakeSender{}})
	if res, _ := r.notify(t, wire.NotifyParams{}); res != nil {
		t.Fatal("empty notification accepted")
	}
}
