// Package tailnet finds the other machines on the user's tailnet and tells the
// daemon who is calling it. Everything Tailscale-specific hides behind Network
// so that the rest of telepane, and its tests, do not need Tailscale.
package tailnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// ErrUnavailable means Tailscale is missing, stopped or logged out.
var ErrUnavailable = errors.New("tailnet: tailscale is not available")

// Peer is one node of the tailnet.
type Peer struct {
	// Name is the short host name: the first DNS label, lower case.
	Name    string
	DNSName string
	// Addrs are the tailnet addresses, IPv4 first.
	Addrs  []netip.Addr
	Online bool
	OS     string
	// UserID is the owner; 0 for tagged nodes.
	UserID int64
	Tagged bool
	// Tags are the Tailscale ACL tags on this node, such as "tag:dev".
	Tags []string
}

// Identity is who owns the node a connection came from.
type Identity struct {
	Node   string
	Login  string
	UserID int64
	Tagged bool
	Tags   []string
}

// Network is what the daemon needs from Tailscale.
type Network interface {
	// Self returns this node.
	Self(ctx context.Context) (Peer, error)
	// Peers returns every other node in the tailnet, online or not.
	Peers(ctx context.Context) ([]Peer, error)
	// WhoIs says who owns the node at remote.
	WhoIs(ctx context.Context, remote netip.AddrPort) (Identity, error)
}

// PrimaryAddr returns the preferred tailnet address from addrs: the first IPv4
// address if present, otherwise the first valid address (IPv6).
func PrimaryAddr(addrs []netip.Addr) (netip.Addr, bool) {
	for _, a := range addrs {
		if a.Is4() {
			return a, true
		}
	}
	for _, a := range addrs {
		if a.IsValid() {
			return a, true
		}
	}
	return netip.Addr{}, false
}

// SamePeers filters peers to those owned by self's user or carrying any tag
// listed in allowTags. Without allowTags, tagged nodes never match.
func SamePeers(self Peer, peers []Peer, allowTags ...string) []Peer {
	var out []Peer
	for _, p := range peers {
		if p.Name == self.Name {
			continue
		}
		if !p.Tagged && p.UserID != 0 && p.UserID == self.UserID {
			out = append(out, p)
			continue
		}
		if p.Tagged && hasAllowedTag(p.Tags, allowTags) {
			out = append(out, p)
		}
	}
	return out
}

// Dialable filters peers to those worth dialling: SamePeers, minus nodes that
// run a mobile or TV operating system, which cannot host a daemon and would
// show up for ever as unreachable. An empty or unknown OS is kept.
func Dialable(self Peer, peers []Peer, allowTags ...string) []Peer {
	var out []Peer
	for _, p := range SamePeers(self, peers, allowTags...) {
		switch strings.ToLower(p.OS) {
		case "ios", "ipados", "android", "tvos", "watchos", "visionos":
			continue
		}
		out = append(out, p)
	}
	return out
}

// Authorize reports whether the caller at remote may use this daemon: the
// caller must be a tailnet node owned by the same user as self, owned by a
// login listed in allowLogins, or a tagged node carrying a tag listed in
// allowTags. Unknown addresses and unallowed nodes are refused.
func Authorize(ctx context.Context, n Network, self Peer, remote net.Addr, allowLogins, allowTags []string) error {
	ap, err := addrPort(remote)
	if err != nil {
		return fmt.Errorf("tailnet: refusing caller: %w", err)
	}
	id, err := n.WhoIs(ctx, ap)
	if err != nil {
		return fmt.Errorf("tailnet: refusing %s: cannot identify caller: %w", ap.Addr(), err)
	}
	if id.Tagged {
		if hasAllowedTag(id.Tags, allowTags) {
			return nil
		}
		return fmt.Errorf("tailnet: refusing %s: node %q is a tagged node, not owned by a user", ap.Addr(), id.Node)
	}
	if id.UserID != 0 && id.UserID == self.UserID {
		return nil
	}
	for _, l := range allowLogins {
		if id.Login != "" && strings.EqualFold(l, id.Login) {
			return nil
		}
	}
	return fmt.Errorf("tailnet: refusing %s: node %q belongs to %q, who is not this daemon's user and is not allowed", ap.Addr(), id.Node, id.Login)
}

func hasAllowedTag(nodeTags, allowTags []string) bool {
	for _, allowed := range allowTags {
		if allowed == "" {
			continue
		}
		for _, tag := range nodeTags {
			if strings.EqualFold(tag, allowed) {
				return true
			}
		}
	}
	return false
}

func addrPort(a net.Addr) (netip.AddrPort, error) {
	if a == nil {
		return netip.AddrPort{}, errors.New("no remote address")
	}
	if t, ok := a.(*net.TCPAddr); ok {
		ip, ok := netip.AddrFromSlice(t.IP)
		if !ok {
			return netip.AddrPort{}, fmt.Errorf("invalid remote address %q", a)
		}
		return netip.AddrPortFrom(ip.Unmap(), uint16(t.Port)), nil
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("invalid remote address %q", a)
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), nil
}

// Static is an in-memory Network for tests and for the loopback test mode.
// WhoIs looks up the caller's address in Identities.
type Static struct {
	SelfPeer   Peer
	PeerList   []Peer
	Identities map[netip.Addr]Identity
}

// Self implements Network.
func (s *Static) Self(context.Context) (Peer, error) { return s.SelfPeer, nil }

// Peers implements Network.
func (s *Static) Peers(context.Context) ([]Peer, error) {
	return append([]Peer(nil), s.PeerList...), nil
}

// WhoIs implements Network.
func (s *Static) WhoIs(_ context.Context, remote netip.AddrPort) (Identity, error) {
	if id, ok := s.Identities[remote.Addr().Unmap()]; ok {
		return id, nil
	}
	return Identity{}, fmt.Errorf("tailnet: %s is not a tailnet address", remote.Addr())
}

// Identity lookups cost a process each, and any node that can reach the daemon
// may trigger one, so the answer for an address, good or bad, is kept briefly.
const (
	// IdentityTTL is how long CacheIdentities keeps an answer.
	IdentityTTL = 5 * time.Second
	// maxCachedIdentities bounds the cache; expired entries go first.
	maxCachedIdentities = 1024
)

type identityEntry struct {
	done    chan struct{}
	id      Identity
	err     error
	expires time.Time
}

type identityCache struct {
	Network
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[netip.Addr]*identityEntry
}

// CacheIdentities wraps n so that WhoIs answers are remembered per address
// (not per port) for ttl, failures included, and concurrent lookups for one
// address share a single call. Other methods pass through. A lookup ended by
// its caller's context is not remembered.
func CacheIdentities(n Network, ttl time.Duration) Network {
	return &identityCache{Network: n, ttl: ttl, now: time.Now, entries: map[netip.Addr]*identityEntry{}}
}

// WhoIs implements Network.
func (c *identityCache) WhoIs(ctx context.Context, remote netip.AddrPort) (Identity, error) {
	addr := remote.Addr().Unmap()
	for {
		c.mu.Lock()
		e, ok := c.entries[addr]
		if ok {
			select {
			case <-e.done:
				if !c.now().Before(e.expires) {
					delete(c.entries, addr)
					ok = false
				}
			default:
			}
		}
		if !ok {
			e = &identityEntry{done: make(chan struct{})}
			c.makeRoom()
			c.entries[addr] = e
			c.mu.Unlock()
			e.id, e.err = c.Network.WhoIs(ctx, remote)
			c.mu.Lock()
			e.expires = c.now().Add(c.ttl)
			if e.err != nil && ctx.Err() != nil {
				delete(c.entries, addr) // the caller gave up; say nothing about the address
			}
			c.mu.Unlock()
			close(e.done)
			return e.id, e.err
		}
		c.mu.Unlock()
		select {
		case <-e.done:
		case <-ctx.Done():
			return Identity{}, ctx.Err()
		}
		c.mu.Lock()
		cur := c.entries[addr]
		c.mu.Unlock()
		if cur != e && e.err != nil {
			continue // the leader was cancelled; look up again
		}
		return e.id, e.err
	}
}

// makeRoom evicts finished, expired entries, and an arbitrary one if the cache
// is still full. The caller holds mu.
func (c *identityCache) makeRoom() {
	if len(c.entries) < maxCachedIdentities {
		return
	}
	now := c.now()
	for a, e := range c.entries {
		select {
		case <-e.done:
			if !now.Before(e.expires) {
				delete(c.entries, a)
			}
		default:
		}
	}
	for a, e := range c.entries {
		if len(c.entries) < maxCachedIdentities {
			return
		}
		select {
		case <-e.done:
			delete(c.entries, a)
		default:
		}
	}
}
