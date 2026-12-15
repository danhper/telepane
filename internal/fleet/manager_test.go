package fleet

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// liveNetwork is a tailnet.Network whose peers the test can change.
type liveNetwork struct {
	mu    sync.Mutex
	self  tailnet.Peer
	peers []tailnet.Peer
}

func (n *liveNetwork) Self(context.Context) (tailnet.Peer, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.self, nil
}

func (n *liveNetwork) Peers(context.Context) ([]tailnet.Peer, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]tailnet.Peer(nil), n.peers...), nil
}

func (n *liveNetwork) WhoIs(context.Context, netip.AddrPort) (tailnet.Identity, error) {
	return tailnet.Identity{}, fmt.Errorf("unused")
}

func (n *liveNetwork) set(peers ...tailnet.Peer) {
	n.mu.Lock()
	n.peers = peers
	n.mu.Unlock()
}

func peer(name string, last byte, user int64, online bool) tailnet.Peer {
	return tailnet.Peer{
		Name: name, Online: online, UserID: user,
		Addrs: []netip.Addr{netip.AddrFrom4([4]byte{100, 64, 0, last})},
	}
}

func TestManagerFollowsPeerList(t *testing.T) {
	// Two "peers" on loopback; the dialer maps tailnet addresses to them.
	pubB := NewPublisher(PublisherOptions{Host: "bravo", Target: noTmux(t), Interval: 20 * time.Millisecond})
	pubC := NewPublisher(PublisherOptions{Host: "charlie", Target: noTmux(t), Interval: 20 * time.Millisecond})
	runPublisher(t, pubB)
	runPublisher(t, pubC)
	tsB, tsC := startServer(t, pubB, ""), startServer(t, pubC, "")

	var mu sync.Mutex
	dialed := map[string]int{}
	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		mu.Lock()
		dialed[addr]++
		mu.Unlock()
		target := map[string]string{
			"100.64.0.2:29808": tsB.addr,
			"100.64.0.3:29808": tsC.addr,
		}[addr]
		if target == "" {
			return nil, fmt.Errorf("unreachable %s", addr)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", target)
	}

	network := &liveNetwork{self: peer("alpha", 1, 11, true)}
	network.set(peer("bravo", 2, 11, true))
	cache := &Cache{Dir: t.TempDir()}
	m := NewManager(ManagerOptions{
		Network: network, Discover: true, Self: "alpha", Cache: cache, Dial: dial,
		Refresh: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	defer func() { cancel(); <-done }()

	hostsNamed := func() map[string]HostFile {
		hs, _ := cache.ReadHosts()
		out := map[string]HostFile{}
		for _, h := range hs {
			out[h.Host] = h
		}
		return out
	}

	tmuxtest.Eventually(t, "bravo connected", func() bool { return hostsNamed()["bravo"].Connected })
	if got := hostsNamed()["bravo"].Addr; got != "100.64.0.2:29808" {
		t.Errorf("addr = %q", got)
	}

	// Charlie joins; a tagged node, another user's node and ourselves are
	// ignored; an offline peer still gets an entry.
	tagged := peer("delta", 4, 0, true)
	tagged.Tagged = true
	network.set(
		peer("bravo", 2, 11, true), peer("charlie", 3, 11, true), tagged,
		peer("echo", 5, 22, true), peer("alpha", 1, 11, true), peer("foxtrot", 6, 11, false),
	)
	tmuxtest.Eventually(t, "charlie connected", func() bool { return hostsNamed()["charlie"].Connected })
	tmuxtest.Eventually(t, "offline peer has an entry", func() bool {
		h, ok := hostsNamed()["foxtrot"]
		return ok && !h.Connected && h.Error != ""
	})
	hs := hostsNamed()
	for _, name := range []string{"delta", "echo", "alpha"} {
		if _, ok := hs[name]; ok {
			t.Errorf("subscribed to %s", name)
		}
	}
	mu.Lock()
	for _, a := range []string{"100.64.0.4:29808", "100.64.0.5:29808", "100.64.0.1:29808"} {
		if dialed[a] != 0 {
			t.Errorf("dialled %s", a)
		}
	}
	mu.Unlock()

	// A peer that stops qualifying (here: reported as a phone) loses its entry.
	phone := peer("charlie", 3, 11, true)
	phone.OS = "iOS"
	network.set(peer("bravo", 2, 11, true), phone)
	tmuxtest.Eventually(t, "charlie removed once it is a phone", func() bool {
		_, ok := hostsNamed()["charlie"]
		return !ok
	})
	network.set(peer("bravo", 2, 11, true), peer("charlie", 3, 11, true))
	tmuxtest.Eventually(t, "charlie back", func() bool { return hostsNamed()["charlie"].Connected })

	// Bravo leaves the tailnet: its subscriber stops and its entry goes.
	if err := cache.writeMirror("bravo", "state", "f", []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	network.set(peer("charlie", 3, 11, true))
	tmuxtest.Eventually(t, "bravo removed", func() bool {
		_, ok := hostsNamed()["bravo"]
		return !ok && !exists(filepath.Join(cache.Dir, "mirror", "bravo"))
	})
	if !hostsNamed()["charlie"].Connected {
		t.Error("charlie affected by bravo leaving")
	}
	// And it stays removed (the subscriber really stopped).
	time.Sleep(100 * time.Millisecond)
	if _, ok := hostsNamed()["bravo"]; ok {
		t.Error("bravo came back")
	}
}

func TestManagerExtraHosts(t *testing.T) {
	pub := NewPublisher(PublisherOptions{Host: "golf", Target: noTmux(t), Interval: 20 * time.Millisecond})
	runPublisher(t, pub)
	ts := startServer(t, pub, "")
	var mu sync.Mutex
	var addrs []string
	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		mu.Lock()
		addrs = append(addrs, addr)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ts.addr)
	}
	cache := &Cache{Dir: t.TempDir()}
	// An entry left by an earlier run for a host that is no longer a peer.
	if err := cache.WriteHost(&HostFile{Host: "ghost", Addr: "ghost:4000"}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerOptions{
		Hosts: []string{"golf:1234", "hotel", "alpha"}, Port: 4000, Self: "alpha", Cache: cache, Dial: dial,
		Refresh: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	tmuxtest.Eventually(t, "both hosts connected", func() bool {
		hs, _ := cache.ReadHosts()
		return len(hs) == 2 && hs[0].Connected && hs[1].Connected
	})
	hs, _ := cache.ReadHosts()
	if hs[0].Host != "golf" || hs[0].Addr != "golf:1234" || hs[1].Host != "hotel" || hs[1].Addr != "hotel:4000" {
		t.Errorf("hosts = %+v", hs)
	}
}
