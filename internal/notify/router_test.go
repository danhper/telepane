package notify

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/wire"
)

var t0 = time.Unix(10_000, 0)

func TestPlan(t *testing.T) {
	const away = 10 * time.Minute
	self := func(at int64) Candidate { return Candidate{Host: "me", Self: true, ActiveAt: at} }
	peer := func(name string, at int64) Candidate { return Candidate{Host: name, Addr: name + ":1", ActiveAt: at} }
	now := t0.Unix()
	hosts := func(cs []Candidate) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Host)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		cands []Candidate
		want  []string
	}{
		{"peer is more recent", []Candidate{self(now - 100), peer("b", now-5)}, []string{"b", "me"}},
		{"self is more recent", []Candidate{self(now - 5), peer("b", now-100)}, []string{"me", "b"}},
		{"tie goes to self", []Candidate{peer("b", now-5), self(now - 5)}, []string{"me", "b"}},
		{"tie between peers is by name", []Candidate{peer("c", now-5), peer("b", now-5), self(0)}, []string{"b", "c", "me"}},
		{"all zero", []Candidate{self(0), peer("b", 0)}, []string{"me"}},
		{"only self", []Candidate{self(0)}, []string{"me"}},
		{"everyone away", []Candidate{self(now - 3600), peer("b", now-700)}, []string{"me"}},
		{"just inside away", []Candidate{self(0), peer("b", now-600)}, []string{"b", "me"}},
		{"stale host is not a fallback", []Candidate{peer("b", now-5), peer("c", now-3600), self(0)}, []string{"b", "me"}},
		{"self last when idle", []Candidate{self(now - 3600), peer("b", now-5)}, []string{"b", "me"}},
	} {
		if got := hosts(Plan(tc.cands, t0, away)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// fakeSender records what would have been shown.
type fakeSender struct {
	mu   sync.Mutex
	got  []Notification
	fail error
}

func (f *fakeSender) Send(_ context.Context, n Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.got = append(f.got, n)
	return nil
}

func (f *fakeSender) titles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, n := range f.got {
		out = append(out, n.Title)
	}
	return out
}

// rig is a router with fake peers. calls records the peers called, in order.
type rig struct {
	sender  *fakeSender
	router  *Router
	now     time.Time
	calls   []string
	peers   []Peer
	failing map[string]bool
	clients []fleet.Client
	selfAt  int64
	mu      sync.Mutex
}

func newRig(t *testing.T, mode string, peers ...Peer) *rig {
	t.Helper()
	r := &rig{sender: &fakeSender{}, now: t0, peers: peers, failing: map[string]bool{}}
	cfg := config.Default().Notify
	cfg.Route = mode
	r.router = NewRouter(Options{
		Self: "me", Config: cfg, Sender: r.sender,
		ActiveAt: func() int64 { return r.selfAt },
		Peers:    func() []Peer { return r.peers },
		Clients:  func(context.Context) ([]fleet.Client, error) { return r.clients, nil },
		Now:      func() time.Time { return r.now },
		Forward: func(_ context.Context, addr string, p wire.NotifyParams) (*wire.NotifyResult, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, addr)
			if p.Route {
				t.Errorf("forwarded with Route set")
			}
			if r.failing[addr] {
				return nil, errors.New("down")
			}
			return &wire.NotifyResult{Status: wire.NotifyDelivered, Host: addr}, nil
		},
	})
	return r
}

func (r *rig) notify(p wire.NotifyParams) (*wire.NotifyResult, error) {
	p.Route = true
	return r.router.Handle(context.Background(), p)
}

func online(name string, activeAgo int64) Peer {
	return Peer{Host: name, Addr: name + ":1", Online: true, ActiveAt: t0.Unix() - activeAgo}
}

func TestRouteActive(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selfAgo   int64 // 0: never active
		peers     []Peer
		failing   []string
		wantHost  string // who handled it
		wantCalls []string
		wantErr   bool
	}{
		{"peer more recent", 100, []Peer{online("b", 5)}, nil, "b:1", []string{"b:1"}, false},
		{"self more recent", 5, []Peer{online("b", 100)}, nil, "me", nil, false},
		{"tie goes to self", 5, []Peer{online("b", 5)}, nil, "me", nil, false},
		{"all zero", 0, []Peer{{Host: "b", Addr: "b:1", Online: true}}, nil, "me", nil, false},
		{"offline peer is ignored", 100, []Peer{{Host: "b", Addr: "b:1", ActiveAt: t0.Unix() - 1}}, nil, "me", nil, false},
		{"everyone away", 3600, []Peer{online("b", 1200)}, nil, "me", nil, false},
		{"failing peer falls back to the next", 100, []Peer{online("b", 5), online("c", 50)}, []string{"b:1"}, "c:1", []string{"b:1", "c:1"}, false},
		{"all peers failing ends local", 100, []Peer{online("b", 5), online("c", 50)}, []string{"b:1", "c:1"}, "me", []string{"b:1", "c:1"}, false},
		{"self between the failing and the rest", 20, []Peer{online("b", 5), online("c", 50)}, []string{"b:1"}, "me", []string{"b:1"}, false},
	} {
		r := newRig(t, config.RouteActive, tc.peers...)
		if tc.selfAgo > 0 {
			r.selfAt = t0.Unix() - tc.selfAgo
		}
		for _, f := range tc.failing {
			r.failing[f] = true
		}
		res, err := r.notify(wire.NotifyParams{Title: "done", Host: "src"})
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if res.Status != wire.NotifyDelivered || res.Host != tc.wantHost {
			t.Errorf("%s: result %+v, want host %s", tc.name, res, tc.wantHost)
		}
		if !slices.Equal(r.calls, tc.wantCalls) {
			t.Errorf("%s: calls %v, want %v", tc.name, r.calls, tc.wantCalls)
		}
		shown := len(r.sender.titles())
		if (tc.wantHost == "me") != (shown == 1) || shown > 1 {
			t.Errorf("%s: shown locally %d times", tc.name, shown)
		}
	}
}

func TestRouteLocalNeverCallsPeers(t *testing.T) {
	r := newRig(t, config.RouteLocal, online("b", 1))
	if res, err := r.notify(wire.NotifyParams{Title: "x"}); err != nil || res.Host != "me" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(r.calls) != 0 {
		t.Errorf("calls = %v", r.calls)
	}
}

func TestRouteAllDeliversEverywhereOnce(t *testing.T) {
	r := newRig(t, config.RouteAll, online("b", 1), online("c", 2), Peer{Host: "off", Addr: "off:1"})
	res, err := r.notify(wire.NotifyParams{Title: "x"})
	if err != nil || res.Status != wire.NotifyDelivered {
		t.Fatalf("%+v %v", res, err)
	}
	slices.Sort(r.calls)
	if want := []string{"b:1", "c:1"}; !slices.Equal(r.calls, want) {
		t.Errorf("calls = %v, want %v", r.calls, want)
	}
	if n := len(r.sender.titles()); n != 1 {
		t.Errorf("shown locally %d times", n)
	}
	// One failing host does not fail the rest.
	r.failing["b:1"] = true
	if res, err := r.notify(wire.NotifyParams{Title: "y"}); err != nil || res.Status != wire.NotifyDelivered {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRouteAllFailsOnlyWhenNothingShowed(t *testing.T) {
	r := newRig(t, config.RouteAll, online("b", 1))
	r.failing["b:1"] = true
	r.sender.fail = errors.New("no notifier")
	if _, err := r.notify(wire.NotifyParams{Title: "x"}); err == nil {
		t.Fatal("no error although nothing showed it")
	}
}

func TestTitleNamesRemoteSourceOnly(t *testing.T) {
	r := newRig(t, config.RouteLocal)
	for _, p := range []wire.NotifyParams{
		{Title: "a"}, {Title: "b", Host: "ME"}, {Title: "c", Host: "heartland"},
	} {
		if _, err := r.notify(p); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := r.sender.titles(), []string{"a", "b", "heartland: c"}; !slices.Equal(got, want) {
		t.Errorf("titles = %q, want %q", got, want)
	}
}

func TestDedupByKey(t *testing.T) {
	r := newRig(t, config.RouteLocal)
	send := func(key string) string {
		res, err := r.notify(wire.NotifyParams{Title: "x", Key: key})
		if err != nil {
			t.Fatal(err)
		}
		return res.Status
	}
	if send("k") != wire.NotifyDelivered || send("k") != wire.NotifyDuplicate {
		t.Fatal("same key twice was not deduplicated")
	}
	if send("other") != wire.NotifyDelivered {
		t.Error("another key was dropped")
	}
	first, second := send(""), send("")
	if first != wire.NotifyDelivered || second != wire.NotifyDelivered {
		t.Error("empty keys were deduplicated")
	}
	r.now = r.now.Add(DedupWindow - time.Second)
	if send("k") != wire.NotifyDuplicate {
		t.Error("key free before the window ended")
	}
	r.now = r.now.Add(time.Second)
	if send("k") != wire.NotifyDelivered {
		t.Error("key still used after the window")
	}
	if n := len(r.sender.titles()); n != 5 {
		t.Errorf("shown %d times, want 5", n)
	}
}

func TestFailedDeliveryDoesNotUseKey(t *testing.T) {
	r := newRig(t, config.RouteLocal)
	r.sender.fail = errors.New("boom")
	if _, err := r.notify(wire.NotifyParams{Title: "x", Key: "k"}); err == nil {
		t.Fatal("expected an error")
	}
	r.sender.fail = nil
	if res, err := r.notify(wire.NotifyParams{Title: "x", Key: "k"}); err != nil || res.Status != wire.NotifyDelivered {
		t.Fatalf("retry: %+v %v", res, err)
	}
}

func TestSuppressWhenLooking(t *testing.T) {
	recent := t0.Unix() - 5
	old := t0.Unix() - 31
	for _, tc := range []struct {
		name    string
		clients []fleet.Client
		p       wire.NotifyParams
		want    string
	}{
		{"local pane in front", []fleet.Client{{Activity: recent, Pane: "%3"}}, wire.NotifyParams{Pane: "%3"}, wire.NotifySuppressed},
		{"local pane, host named", []fleet.Client{{Activity: recent, Pane: "%3"}}, wire.NotifyParams{Pane: "%3", Host: "me"}, wire.NotifySuppressed},
		{"local pane but client idle", []fleet.Client{{Activity: old, Pane: "%3"}}, wire.NotifyParams{Pane: "%3"}, wire.NotifyDelivered},
		{"another pane", []fleet.Client{{Activity: recent, Pane: "%4"}}, wire.NotifyParams{Pane: "%3"}, wire.NotifyDelivered},
		{"no pane given", []fleet.Client{{Activity: recent, Pane: "%3"}}, wire.NotifyParams{}, wire.NotifyDelivered},
		{"viewer of the remote pane", []fleet.Client{{Activity: recent, Pane: "%9", Target: "heartland:%3"}}, wire.NotifyParams{Pane: "%3", Host: "heartland"}, wire.NotifySuppressed},
		{"viewer, case differs", []fleet.Client{{Activity: recent, Pane: "%9", Target: "heartland:%3"}}, wire.NotifyParams{Pane: "%3", Host: "Heartland"}, wire.NotifySuppressed},
		{"viewer of another pane", []fleet.Client{{Activity: recent, Pane: "%9", Target: "heartland:%4"}}, wire.NotifyParams{Pane: "%3", Host: "heartland"}, wire.NotifyDelivered},
		{"viewer of another host", []fleet.Client{{Activity: recent, Pane: "%9", Target: "other:%3"}}, wire.NotifyParams{Pane: "%3", Host: "heartland"}, wire.NotifyDelivered},
		{"remote pane id matches a local pane", []fleet.Client{{Activity: recent, Pane: "%3"}}, wire.NotifyParams{Pane: "%3", Host: "heartland"}, wire.NotifyDelivered},
		{"idle viewer", []fleet.Client{{Activity: old, Pane: "%9", Target: "heartland:%3"}}, wire.NotifyParams{Pane: "%3", Host: "heartland"}, wire.NotifyDelivered},
	} {
		r := newRig(t, config.RouteLocal)
		r.clients = tc.clients
		tc.p.Title = "x"
		res, err := r.notify(tc.p)
		if err != nil || res.Status != tc.want {
			t.Errorf("%s: %+v %v, want %s", tc.name, res, err, tc.want)
		}
		if shown := len(r.sender.titles()); (tc.want == wire.NotifyDelivered) != (shown == 1) {
			t.Errorf("%s: shown %d times", tc.name, shown)
		}
	}
}

// A routed notification the user is looking at is not sent on to anyone else.
func TestSuppressedOnTargetIsFinal(t *testing.T) {
	r := newRig(t, config.RouteActive, online("b", 1))
	r.router.o.Forward = func(context.Context, string, wire.NotifyParams) (*wire.NotifyResult, error) {
		return &wire.NotifyResult{Status: wire.NotifySuppressed, Host: "b"}, nil
	}
	res, err := r.notify(wire.NotifyParams{Title: "x", Pane: "%3"})
	if err != nil || res.Status != wire.NotifySuppressed || len(r.sender.titles()) != 0 {
		t.Fatalf("%+v %v shown %v", res, err, r.sender.titles())
	}
}

func TestCleansInput(t *testing.T) {
	r := newRig(t, config.RouteLocal)
	if _, err := r.notify(wire.NotifyParams{Title: "a\nb\x1b[31m"}); err != nil {
		t.Fatal(err)
	}
	if got := r.sender.titles()[0]; got != "a b [31m" {
		t.Errorf("title = %q", got)
	}
	if _, err := r.notify(wire.NotifyParams{}); err == nil {
		t.Error("an empty notification was accepted")
	}
}
