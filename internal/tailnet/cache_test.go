package tailnet

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingNet counts WhoIs calls; gate, when set, blocks them until closed.
type countingNet struct {
	Static
	calls atomic.Int32
	gate  chan struct{}
}

func (c *countingNet) WhoIs(ctx context.Context, remote netip.AddrPort) (Identity, error) {
	c.calls.Add(1)
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return Identity{}, ctx.Err()
		}
	}
	return c.Static.WhoIs(ctx, remote)
}

func TestCacheIdentitiesSharesABurst(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.9")
	n := &countingNet{
		Static: Static{Identities: map[netip.Addr]Identity{ip: {Node: "a", Login: "u@example.com", UserID: 1}}},
		gate:   make(chan struct{}),
	}
	c := CacheIdentities(n, time.Minute)
	var wg sync.WaitGroup
	for port := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := c.WhoIs(t.Context(), netip.AddrPortFrom(ip, uint16(1000+port)))
			if err != nil || id.Node != "a" {
				t.Errorf("WhoIs = %+v, %v", id, err)
			}
		}()
	}
	for n.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(n.gate)
	wg.Wait()
	if got := n.calls.Load(); got != 1 {
		t.Fatalf("%d lookups for one address, want 1", got)
	}
}

func TestCacheIdentitiesRemembersFailuresAndExpires(t *testing.T) {
	n := &countingNet{}
	c := CacheIdentities(n, time.Minute).(*identityCache)
	now := time.Now()
	c.now = func() time.Time { return now }
	stranger := netip.MustParseAddrPort("203.0.113.5:4000")
	for range 3 {
		if _, err := c.WhoIs(t.Context(), stranger); err == nil {
			t.Fatal("stranger identified")
		}
	}
	if got := n.calls.Load(); got != 1 {
		t.Fatalf("failure not cached: %d lookups", got)
	}
	now = now.Add(2 * time.Minute)
	_, _ = c.WhoIs(t.Context(), stranger)
	if got := n.calls.Load(); got != 2 {
		t.Fatalf("expired entry not looked up again: %d lookups", got)
	}
}

func TestCacheIdentitiesIgnoresCancelledLookups(t *testing.T) {
	n := &countingNet{gate: make(chan struct{})}
	c := CacheIdentities(n, time.Minute)
	addr := netip.MustParseAddrPort("203.0.113.6:1")
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() { _, err := c.WhoIs(ctx, addr); errc <- err }()
	for n.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	close(n.gate)
	_, _ = c.WhoIs(t.Context(), addr)
	if got := n.calls.Load(); got != 2 {
		t.Fatalf("cancelled lookup was remembered: %d lookups", got)
	}
}
