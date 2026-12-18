package tailnet

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const statusFixture = `{
  "Version": "1.0",
  "BackendState": "Running",
  "Self": {"HostName": "Alpha", "DNSName": "alpha.example.ts.net.", "OS": "linux", "UserID": 11,
           "TailscaleIPs": ["fd7a:115c:a1e0::1", "100.64.0.1"], "Online": true},
  "Peer": {
    "k1": {"HostName": "bravo", "DNSName": "Bravo.example.ts.net.", "OS": "macOS", "UserID": 11,
           "TailscaleIPs": ["100.64.0.2"], "Online": true},
    "k2": {"HostName": "charlie", "DNSName": "charlie.example.ts.net.", "OS": "linux", "UserID": 11,
           "TailscaleIPs": ["100.64.0.3"], "Online": false},
    "k3": {"HostName": "delta", "DNSName": "delta.example.ts.net.", "UserID": 1152921504606846976,
           "TailscaleIPs": ["100.64.0.4"], "Online": true, "Tags": ["tag:server"]},
    "k4": {"HostName": "echo", "DNSName": "echo.example.ts.net.", "UserID": 22,
           "TailscaleIPs": ["100.64.0.5"], "Online": true},
    "k5": {"HostName": "foxtrot"}
  },
  "User": {"11": {"LoginName": "user@example.com"}}
}`

const whoisFixture = `{
  "Node": {"Name": "bravo.example.ts.net.", "ComputedName": "bravo", "User": 11, "Addresses": ["100.64.0.2/32"]},
  "UserProfile": {"ID": 11, "LoginName": "user@example.com", "DisplayName": "Example"},
  "CapMap": null
}`

const whoisTagged = `{"Node": {"Name": "delta.example.ts.net.", "User": 1152921504606846976, "Tags": ["tag:server"]},
 "UserProfile": {"ID": 1152921504606846976, "LoginName": "tagged-devices"}}`

type fakeRun struct {
	calls  atomic.Int32
	status string
	whois  string
	err    error
}

func (f *fakeRun) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	switch args[0] {
	case "status":
		return []byte(f.status), nil
	case "whois":
		if args[1] != "--json" {
			return nil, errors.New("bad args")
		}
		return []byte(f.whois), nil
	}
	return nil, errors.New("unknown command")
}

func TestCLIStatus(t *testing.T) {
	f := &fakeRun{status: statusFixture}
	n := newCLI("tailscale", f.run)
	ctx := context.Background()
	self, err := n.Self(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if self.Name != "alpha" || self.UserID != 11 || !self.Online || self.Addrs[0] != netip.MustParseAddr("100.64.0.1") {
		t.Errorf("self = %+v", self)
	}
	peers, err := n.Peers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range peers {
		names = append(names, p.Name)
	}
	if got := strings.Join(names, ","); got != "bravo,charlie,delta,echo,foxtrot" {
		t.Fatalf("peers = %s", got)
	}
	if peers[0].DNSName != "Bravo.example.ts.net" || peers[0].OS != "macOS" {
		t.Errorf("bravo = %+v", peers[0])
	}
	if !peers[2].Tagged || peers[2].UserID != 0 {
		t.Errorf("delta = %+v", peers[2])
	}
	if f.calls.Load() != 1 {
		t.Errorf("status ran %d times, want 1 (cached)", f.calls.Load())
	}
	same := SamePeers(self, peers)
	if len(same) != 2 || same[0].Name != "bravo" || same[1].Name != "charlie" {
		t.Errorf("SamePeers = %+v", same)
	}
}

func TestCLICacheExpires(t *testing.T) {
	f := &fakeRun{status: statusFixture}
	n := newCLI("tailscale", f.run)
	now := time.Unix(1000, 0)
	n.now = func() time.Time { return now }
	ctx := context.Background()
	_, _ = n.Peers(ctx)
	now = now.Add(statusTTL + time.Second)
	_, _ = n.Peers(ctx)
	if f.calls.Load() != 2 {
		t.Errorf("calls = %d, want 2", f.calls.Load())
	}
}

func TestCLIUnavailable(t *testing.T) {
	ctx := context.Background()
	for name, n := range map[string]Network{
		"no binary":  NewCLI(""),
		"run error":  newCLI("tailscale", (&fakeRun{err: errors.New("exit 1")}).run),
		"stopped":    newCLI("tailscale", (&fakeRun{status: `{"BackendState":"Stopped"}`}).run),
		"logged out": newCLI("tailscale", (&fakeRun{status: `{"BackendState":"NeedsLogin"}`}).run),
	} {
		if _, err := n.Self(ctx); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: err = %v, want ErrUnavailable", name, err)
		}
	}
}

func TestCLIWhoIs(t *testing.T) {
	ctx := context.Background()
	n := newCLI("tailscale", (&fakeRun{whois: whoisFixture}).run)
	id, err := n.WhoIs(ctx, netip.MustParseAddrPort("100.64.0.2:5000"))
	if err != nil {
		t.Fatal(err)
	}
	if id.Node != "bravo" || id.Login != "user@example.com" || id.UserID != 11 || id.Tagged || len(id.Tags) != 0 {
		t.Errorf("id = %+v", id)
	}
	n = newCLI("tailscale", (&fakeRun{whois: whoisTagged}).run)
	id, err = n.WhoIs(ctx, netip.MustParseAddrPort("100.64.0.4:5000"))
	if err != nil || !id.Tagged || id.UserID != 0 || id.Login != "" || len(id.Tags) == 0 {
		t.Errorf("tagged id = %+v, %v", id, err)
	}
}

func TestAuthorize(t *testing.T) {
	self := Peer{Name: "alpha", UserID: 11}
	n := &Static{
		SelfPeer: self,
		Identities: map[netip.Addr]Identity{
			netip.MustParseAddr("100.64.0.2"):        {Node: "bravo", Login: "user@example.com", UserID: 11},
			netip.MustParseAddr("fd7a:115c:a1e0::2"): {Node: "bravo", Login: "user@example.com", UserID: 11},
			netip.MustParseAddr("100.64.0.4"):        {Node: "delta", Login: "tagged-devices", Tagged: true, Tags: []string{"tag:prod"}},
			netip.MustParseAddr("100.64.0.8"):        {Node: "devbox", Login: "tagged-devices", Tagged: true, Tags: []string{"tag:Dev"}},
			netip.MustParseAddr("100.64.0.5"):        {Node: "echo", Login: "Other@Example.com", UserID: 22},
			netip.MustParseAddr("100.64.0.6"):        {Node: "golf", Login: "third@example.com", UserID: 33},
			netip.MustParseAddr("127.0.0.1"):         {Node: "alpha", Login: "user@example.com", UserID: 11},
		},
	}
	allow := []string{"other@example.com"}
	allowTags := []string{"tag:dev"}
	tests := []struct {
		name    string
		remote  net.Addr
		wantErr string
	}{
		{"same user", &net.TCPAddr{IP: net.ParseIP("100.64.0.2"), Port: 1}, ""},
		{"same user ipv4-in-ipv6", &net.TCPAddr{IP: net.ParseIP("::ffff:100.64.0.2"), Port: 1}, ""},
		{"same user ipv6", &net.TCPAddr{IP: net.ParseIP("fd7a:115c:a1e0::2"), Port: 1}, ""},
		{"tagged denied", &net.TCPAddr{IP: net.ParseIP("100.64.0.4"), Port: 1}, "tagged"},
		{"tagged allowed", &net.TCPAddr{IP: net.ParseIP("100.64.0.8"), Port: 1}, ""},
		{"other user allowed by login", &net.TCPAddr{IP: net.ParseIP("100.64.0.5"), Port: 1}, ""},
		{"other user not allowed", &net.TCPAddr{IP: net.ParseIP("100.64.0.6"), Port: 1}, "not allowed"},
		{"unknown address", &net.TCPAddr{IP: net.ParseIP("100.64.0.99"), Port: 1}, "cannot identify"},
		{"loopback unknown to tailscale", &net.TCPAddr{IP: net.ParseIP("127.0.0.2"), Port: 1}, "cannot identify"},
		{"loopback in static mode", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}, ""},
		{"unparsable", fakeAddr("nonsense"), "invalid remote"},
		{"nil", nil, "no remote"},
	}
	for _, tt := range tests {
		err := Authorize(context.Background(), n, self, tt.remote, allow, allowTags)
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tt.name, err)
		case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
			t.Errorf("%s: err = %v, want containing %q", tt.name, err, tt.wantErr)
		}
	}
	// A zero user id must never match a zero id on self.
	zero := Peer{Name: "alpha"}
	n.Identities[netip.MustParseAddr("100.64.0.7")] = Identity{Node: "x"}
	if err := Authorize(context.Background(), n, zero, &net.TCPAddr{IP: net.ParseIP("100.64.0.7"), Port: 1}, nil, nil); err == nil {
		t.Error("zero user ids matched")
	}
}

type fakeAddr string

func (a fakeAddr) Network() string { return "fake" }
func (a fakeAddr) String() string  { return string(a) }

func TestDialableSkipsMobileAndTV(t *testing.T) {
	self := Peer{Name: "me", UserID: 7}
	mk := func(name, os string, user int64) Peer {
		return Peer{Name: name, OS: os, UserID: user}
	}
	peers := []Peer{
		mk("laptop", "macOS", 7), mk("server", "linux", 7), mk("unknown", "", 7), mk("odd", "plan9", 7),
		mk("phone", "iOS", 7), mk("pad", "iPadOS", 7), mk("droid", "android", 7), mk("tv", "tvOS", 7),
		mk("shout", "ANDROID", 7), mk("other", "linux", 8), mk("me", "linux", 7),
	}
	var got []string
	for _, p := range Dialable(self, peers) {
		got = append(got, p.Name)
	}
	if want := "laptop,server,unknown,odd"; strings.Join(got, ",") != want {
		t.Errorf("Dialable = %v, want %s", got, want)
	}
	peers = append(peers,
		Peer{Name: "devvm", OS: "linux", Tagged: true, Tags: []string{"tag:dev"}},
		Peer{Name: "prodvm", OS: "linux", Tagged: true, Tags: []string{"tag:prod"}},
	)
	got = nil
	for _, p := range Dialable(self, peers, "tag:dev") {
		got = append(got, p.Name)
	}
	if want := "laptop,server,unknown,odd,devvm"; strings.Join(got, ",") != want {
		t.Errorf("Dialable with allowTags = %v, want %s", got, want)
	}
}

func TestPrimaryAddr(t *testing.T) {
	v4 := netip.MustParseAddr("100.64.0.1")
	v6 := netip.MustParseAddr("fd7a:115c:a1e0::1")
	if a, ok := PrimaryAddr([]netip.Addr{v6, v4}); !ok || a != v4 {
		t.Fatalf("dual-stack = %v, %v; want %v", a, ok, v4)
	}
	if a, ok := PrimaryAddr([]netip.Addr{v6}); !ok || a != v6 {
		t.Fatalf("ipv6-only = %v, %v; want %v", a, ok, v6)
	}
	if _, ok := PrimaryAddr(nil); ok {
		t.Fatal("empty addrs returned ok")
	}
}

func TestCLIStatusCancelDoesNotBlockWaiter(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	n := newCLI("tailscale", func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
			return []byte(statusFixture), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	// Leader blocks in `tailscale status`.
	leaderDone := make(chan error, 1)
	go func() {
		_, err := n.Self(context.Background())
		leaderDone <- err
	}()
	<-started

	// Waiter cancels quickly and must return without waiting for leader.
	wctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := n.Peers(wctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter err = %v, want DeadlineExceeded", err)
	}
	close(release)
	if err := <-leaderDone; err != nil {
		t.Fatalf("leader err = %v", err)
	}
}
