package fleet

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// rawPeer is a fleet publisher that sends whatever the test says.
type rawPeer struct {
	addr string
	ln   net.Listener
	wg   sync.WaitGroup
}

func startRawPeer(t *testing.T, msgs func() []wire.Message) *rawPeer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &rawPeer{addr: ln.Addr().String(), ln: ln}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				defer nc.Close()
				c := wire.NewConn(nc)
				defer c.Close()
				h, err := wire.ReadHello(c)
				if err != nil {
					return
				}
				if wire.Accept(c, h, &wire.HelloAck{Host: "bravo"}) != nil {
					return
				}
				for _, m := range msgs() {
					if c.Write(m) != nil {
						return
					}
				}
				_, _ = c.Read() // hold the link open until the subscriber leaves
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); p.wg.Wait() })
	return p
}

func runSub(t *testing.T, o SubscriberOptions) {
	t.Helper()
	sub := NewSubscriber(o)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = sub.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func mirrored(t *testing.T, cache *Cache, host string) map[string]int {
	t.Helper()
	out := map[string]int{}
	root := cache.mirrorRoot(host)
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if st, serr := os.Stat(p); serr == nil {
				rel, _ := filepath.Rel(root, p)
				out[filepath.ToSlash(rel)] = int(st.Size())
			}
		}
		return nil
	})
	return out
}

func TestSubscriberRefusesOversizedAndExcessFiles(t *testing.T) {
	old1, old2, old3 := maxChannelFiles, maxChannelBytes, maxHostChannels
	maxChannelFiles, maxChannelBytes, maxHostChannels = 4, 100, 2
	t.Cleanup(func() { maxChannelFiles, maxChannelBytes, maxHostChannels = old1, old2, old3 })

	small := func(ch, path string, n int) wire.Message {
		return &wire.StateFile{Channel: ch, Path: path, Data: []byte(strings.Repeat("x", n)), ModTime: 1}
	}
	peer := startRawPeer(t, func() []wire.Message {
		msgs := []wire.Message{
			small("c", "ok1", 10),
			// The publisher's own limit is 1 MiB per file.
			&wire.StateFile{Channel: "c", Path: "huge", Data: make([]byte, maxMirrorFile+1)},
			small("c", "ok2", 10),
			small("c", "ok3", 10),
			small("c", "ok4", 10),
			small("c", "ok5", 10), // fifth file: over the file count
			small("c", "ok1", 20), // replacing a file stays within the limits
			small("b", "big1", 60),
			small("b", "big2", 60), // over the byte limit of the channel
			small("d", "third", 5), // third channel: over the channel count
			small("other", "x", 5),
			small("c", "ok1", 21), // last: once it is stored, everything before was handled
		}
		return append(msgs, &wire.Event{Kind: wire.EventSynced})
	})
	cache := &Cache{Dir: t.TempDir()}
	runSub(t, SubscriberOptions{Host: "bravo", Addr: peer.addr, Self: "alpha", Cache: cache})

	want := map[string]int{
		"c/ok1": 21, "c/ok2": 10, "c/ok3": 10, "c/ok4": 10,
		"b/big1": 60,
	}
	tmuxtest.Eventually(t, "the valid files to arrive", func() bool {
		got := mirrored(t, cache, "bravo")
		for k, v := range want {
			if got[k] != v {
				return false
			}
		}
		return true
	})
	// Synced has been processed once the pruning is done; give the refused
	// files no more time than the valid ones had: they come first or last in
	// one ordered stream, so by now every message was handled.
	tmuxtest.Eventually(t, "the host to be connected", func() bool {
		hs, _ := cache.ReadHosts()
		return len(hs) == 1 && hs[0].Connected
	})
	got := mirrored(t, cache, "bravo")
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("refused file %s was stored", k)
		}
	}
}

// addrConn reports a fixed remote address, as a tailnet peer would have.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c *addrConn) RemoteAddr() net.Addr { return c.remote }

// idNetwork has this host's user (11) and answers WhoIs from a map.
type idNetwork struct {
	ids  map[netip.Addr]tailnet.Identity
	mu   sync.Mutex
	asks int
}

func (n *idNetwork) Self(context.Context) (tailnet.Peer, error) {
	return tailnet.Peer{Name: "alpha", UserID: 11}, nil
}
func (n *idNetwork) Peers(context.Context) ([]tailnet.Peer, error) { return nil, nil }
func (n *idNetwork) WhoIs(_ context.Context, r netip.AddrPort) (tailnet.Identity, error) {
	n.mu.Lock()
	n.asks++
	n.mu.Unlock()
	if id, ok := n.ids[r.Addr()]; ok {
		return id, nil
	}
	return tailnet.Identity{}, os.ErrNotExist
}

func TestManagerChecksIdentityOfDialledPeers(t *testing.T) {
	good := netip.MustParseAddr("100.64.0.2")
	stranger := netip.MustParseAddr("100.64.0.3")
	friend := netip.MustParseAddr("100.64.0.4")
	unknown := netip.MustParseAddr("100.64.0.5")
	network := &idNetwork{ids: map[netip.Addr]tailnet.Identity{
		good:     {Node: "bravo", Login: "me@example.com", UserID: 11},
		stranger: {Node: "mallory", Login: "evil@example.com", UserID: 99},
		friend:   {Node: "friend", Login: "pal@example.com", UserID: 98},
	}}
	peer := startRawPeer(t, func() []wire.Message {
		return []wire.Message{
			&wire.Inventory{Host: "x", Seq: 5, TmuxRunning: true, Panes: []wire.Pane{{ID: "%1"}}},
			&wire.StateFile{Channel: "c", Path: "f", Data: []byte("data")},
			&wire.Event{Kind: wire.EventSynced},
		}
	})
	dialAs := func(ip netip.Addr) DialFunc {
		return func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			nc, err := d.DialContext(ctx, "tcp", peer.addr)
			if err != nil {
				return nil, err
			}
			return &addrConn{Conn: nc, remote: net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, 29808))}, nil
		}
	}
	run := func(t *testing.T, host string, ip netip.Addr, n tailnet.Network, allow []string) (*Cache, func() HostFile) {
		cache := &Cache{Dir: t.TempDir()}
		m := NewManager(ManagerOptions{
			Network: n, AllowLogins: allow, Hosts: []string{host + ":29808"}, Self: "alpha",
			Cache: cache, Dial: dialAs(ip), Refresh: time.Hour,
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = m.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
		return cache, func() HostFile {
			hs, _ := cache.ReadHosts()
			for _, h := range hs {
				if h.Host == host {
					return h
				}
			}
			return HostFile{}
		}
	}

	t.Run("own user's node is trusted", func(t *testing.T) {
		cache, host := run(t, "bravo", good, network, nil)
		tmuxtest.Eventually(t, "connected", func() bool { return host().Connected && host().Seq == 5 })
		tmuxtest.Eventually(t, "mirror file", func() bool { return mirrored(t, cache, "bravo")["c/f"] == 4 })
	})
	t.Run("another user's node is refused", func(t *testing.T) {
		cache, host := run(t, "mallory", stranger, network, nil)
		tmuxtest.Eventually(t, "error recorded", func() bool { return strings.Contains(host().Error, "refused") })
		if h := host(); h.Connected || h.Seq != 0 || len(h.Panes) != 0 {
			t.Errorf("host entry = %+v, want nothing from the peer", h)
		}
		if got := mirrored(t, cache, "mallory"); len(got) != 0 {
			t.Errorf("files stored from a refused peer: %v", got)
		}
	})
	t.Run("unidentifiable address is refused", func(t *testing.T) {
		_, host := run(t, "ghost", unknown, network, nil)
		tmuxtest.Eventually(t, "error recorded", func() bool { return strings.Contains(host().Error, "refused") })
		if host().Connected {
			t.Error("connected to an address that is not on the tailnet")
		}
	})
	t.Run("an allowed login is trusted", func(t *testing.T) {
		_, host := run(t, "pal", friend, network, []string{"pal@example.com"})
		tmuxtest.Eventually(t, "connected", func() bool { return host().Connected })
	})
	t.Run("without a Network nothing is checked", func(t *testing.T) {
		_, host := run(t, "bravo", stranger, nil, nil)
		tmuxtest.Eventually(t, "connected", func() bool { return host().Connected })
	})
	t.Run("loopback needs no identity", func(t *testing.T) {
		network.mu.Lock()
		before := network.asks
		network.mu.Unlock()
		_, host := run(t, "local", netip.MustParseAddr("127.0.0.1"), network, nil)
		tmuxtest.Eventually(t, "connected", func() bool { return host().Connected })
		network.mu.Lock()
		defer network.mu.Unlock()
		if network.asks != before {
			t.Error("loopback peer was looked up")
		}
	})
}
