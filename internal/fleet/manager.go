package fleet

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/wire"
)

// ManagerOptions configures a Manager.
type ManagerOptions struct {
	// Network may be nil when discovery is off.
	Network tailnet.Network
	// AllowLogins are the tailnet logins, besides this host's own user, whose
	// nodes a dialled peer may belong to. Empty means only this user's.
	AllowLogins []string
	// AllowTags are Tailscale ACL tags (such as "tag:dev") accepted for
	// discovery and peer authorization.
	AllowTags []string
	Discover  bool
	// Hosts lists extra peers as "name" or "name:port".
	Hosts []string
	// Port is the default port for discovered and port-less hosts; default
	// wire.DefaultPort.
	Port    int
	Self    string
	Version string
	Cache   *Cache
	Dial    DialFunc
	// Refresh is how often the peer list is re-read; default 30 s.
	Refresh time.Duration
	// Logger receives warnings and debug diagnostics; nil uses slog.Default().
	Logger *slog.Logger
}

// Manager keeps one Subscriber per peer.
type Manager struct {
	o ManagerOptions

	// who is Network with cached identity lookups; nil when there is no
	// Network, in which case dialled peers are not identity-checked.
	who tailnet.Network

	mu   sync.Mutex
	subs map[string]*running
}

type running struct {
	addrs  []string
	cancel context.CancelFunc
	done   chan struct{}
}

// NewManager returns a Manager; call Run to start it.
func NewManager(o ManagerOptions) *Manager {
	if o.Port <= 0 {
		o.Port = wire.DefaultPort
	}
	if o.Refresh <= 0 {
		o.Refresh = 30 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	m := &Manager{o: o, subs: map[string]*running{}}
	if o.Network != nil {
		m.who = tailnet.CacheIdentities(o.Network, tailnet.IdentityTTL)
	}
	return m
}

// authorize is the identity check a dialled peer must pass: the same rule as
// for incoming callers. Peers on this machine are exempt, since the tailnet
// knows nothing about them.
func (m *Manager) authorize(ctx context.Context, remote net.Addr) error {
	if isLoopbackAddr(remote) {
		return nil
	}
	self, err := m.o.Network.Self(ctx)
	if err != nil {
		return err
	}
	return tailnet.Authorize(ctx, m.who, self, remote, m.o.AllowLogins, m.o.AllowTags)
}

func isLoopbackAddr(a net.Addr) bool {
	var ip netip.Addr
	switch a := a.(type) {
	case *net.TCPAddr:
		ip, _ = netip.AddrFromSlice(a.IP)
	case nil:
		return false
	default:
		ap, err := netip.ParseAddrPort(a.String())
		if err != nil {
			return false
		}
		ip = ap.Addr()
	}
	return ip.Unmap().IsLoopback()
}

// Run starts subscribers for the peers it finds, stops those that left the
// tailnet (removing their cache entries) and never subscribes to this host.
// It returns when ctx ends, after every subscriber has stopped.
func (m *Manager) Run(ctx context.Context) error {
	defer m.stopAll()
	t := time.NewTicker(m.o.Refresh)
	defer t.Stop()
	for {
		m.refresh(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// desired computes the peers to subscribe to, by name, with candidate
// host:port addresses (IPv4 first). ok is false when the discovery failed and
// the current set should be kept.
func (m *Manager) desired(ctx context.Context) (map[string][]string, bool) {
	want := map[string][]string{}
	self := m.o.Self
	portStr := strconv.Itoa(m.o.Port)
	if m.o.Discover && m.o.Network != nil {
		me, err := m.o.Network.Self(ctx)
		if err != nil {
			m.o.Logger.Warn("fleet: peer discovery failed", "err", err)
			return nil, false
		}
		peers, err := m.o.Network.Peers(ctx)
		if err != nil {
			m.o.Logger.Warn("fleet: peer discovery failed", "err", err)
			return nil, false
		}
		for _, p := range tailnet.Dialable(me, peers, m.o.AllowTags...) {
			if len(p.Addrs) == 0 || p.Name == self || p.Name == me.Name {
				continue
			}
			addrs := make([]string, 0, len(p.Addrs))
			for _, a := range p.Addrs {
				addrs = append(addrs, net.JoinHostPort(a.String(), portStr))
			}
			want[p.Name] = addrs
		}
	}
	for _, h := range m.o.Hosts {
		name, addr := h, ""
		if host, _, err := net.SplitHostPort(h); err == nil {
			name, addr = host, h
		} else {
			addr = net.JoinHostPort(strings.Trim(h, "[]"), portStr)
		}
		if name == "" || name == self {
			continue
		}
		want[name] = []string{addr}
	}
	for name := range want {
		if err := checkName("host", name); err != nil {
			m.o.Logger.Warn("fleet: ignoring peer", "err", err)
			delete(want, name)
		}
	}
	return want, true
}

func (m *Manager) refresh(ctx context.Context) {
	want, ok := m.desired(ctx)
	if !ok || ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, r := range m.subs {
		if addrs, keep := want[name]; keep && slices.Equal(addrs, r.addrs) {
			continue
		}
		r.cancel()
		<-r.done
		delete(m.subs, name)
		if _, readded := want[name]; !readded {
			if err := m.o.Cache.RemoveHost(name); err != nil {
				m.o.Logger.Warn("fleet: cannot remove host", "host", name, "err", err)
			}
		}
	}
	// Entries left in the cache by an earlier run, for hosts that are no
	// longer peers, would otherwise be listed as offline forever.
	if cached, err := m.o.Cache.ReadHosts(); err == nil {
		for _, h := range cached {
			if _, keep := want[h.Host]; keep {
				continue
			}
			if err := m.o.Cache.RemoveHost(h.Host); err != nil {
				m.o.Logger.Warn("fleet: cannot remove host", "host", h.Host, "err", err)
			}
		}
	}
	for name, addrs := range want {
		if _, have := m.subs[name]; have {
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		so := SubscriberOptions{
			Host: name, Addr: addrs[0], Addrs: addrs, Self: m.o.Self, Version: m.o.Version,
			Cache: m.o.Cache, Dial: m.o.Dial, Logger: m.o.Logger,
		}
		if m.who != nil {
			so.Authorize = m.authorize
		}
		sub := NewSubscriber(so)
		r := &running{addrs: addrs, cancel: cancel, done: make(chan struct{})}
		go func() {
			defer close(r.done)
			_ = sub.Run(sctx)
		}()
		m.subs[name] = r
	}
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, r := range m.subs {
		r.cancel()
		<-r.done
		delete(m.subs, name)
	}
}
