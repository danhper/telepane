package server

import (
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/danhper/telepane/internal/tailnet"
)

// Limits on what strangers can make the daemon do. Any node that can reach the
// port may open connections, and each costs a goroutine and, unless the
// address is known, a `tailscale whois` process. Variables so that tests can
// change them.
var (
	// writeTimeout bounds each write to a peer once its Hello is done. A peer
	// that stops reading while its TCP still acknowledges would otherwise block
	// the session for ever.
	writeTimeout = 10 * time.Second
	// maxConns caps open connections overall.
	maxConns = 256
	// maxConnsPerAddr caps open connections from one remote address.
	maxConnsPerAddr = 16
	// maxAuthorizing caps connections waiting for an identity lookup.
	maxAuthorizing = 8
)

// limiter counts connections. The zero value is ready to use.
type limiter struct {
	mu          sync.Mutex
	total       int
	perAddr     map[netip.Addr]int
	authorizing int

	netOnce sync.Once
	net     tailnet.Network
}

func remoteIP(a net.Addr) netip.Addr {
	if t, ok := a.(*net.TCPAddr); ok {
		if ip, ok := netip.AddrFromSlice(t.IP); ok {
			return ip.Unmap()
		}
	}
	if ap, err := netip.ParseAddrPort(a.String()); err == nil {
		return ap.Addr().Unmap()
	}
	return netip.Addr{}
}

// admit counts a new connection from remote. When a cap is reached ok is
// false and nothing is counted; otherwise the caller must call release.
func (l *limiter) admit(remote net.Addr) (release func(), ok bool) {
	ip := remoteIP(remote)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= maxConns || l.perAddr[ip] >= maxConnsPerAddr {
		return nil, false
	}
	if l.perAddr == nil {
		l.perAddr = map[netip.Addr]int{}
	}
	l.total++
	l.perAddr[ip]++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.total--
		if l.perAddr[ip]--; l.perAddr[ip] <= 0 {
			delete(l.perAddr, ip)
		}
	}, true
}

// beginAuth claims one of the identity-lookup slots.
func (l *limiter) beginAuth() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.authorizing >= maxAuthorizing {
		return false
	}
	l.authorizing++
	return true
}

func (l *limiter) endAuth() {
	l.mu.Lock()
	l.authorizing--
	l.mu.Unlock()
}

// identities returns n with its WhoIs answers cached for a few seconds.
func (l *limiter) identities(n tailnet.Network) tailnet.Network {
	l.netOnce.Do(func() { l.net = tailnet.CacheIdentities(n, tailnet.IdentityTTL) })
	return l.net
}
