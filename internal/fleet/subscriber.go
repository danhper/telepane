package fleet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// DialFunc opens a connection to a peer.
type DialFunc func(ctx context.Context, addr string) (net.Conn, error)

func defaultDial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "tcp", addr)
}

// SubscriberOptions configures a Subscriber.
type SubscriberOptions struct {
	// Host is the peer's name, used for cache paths. It must come from
	// Tailscale or the config, never from what the peer claims.
	Host string
	// Addr is the primary host:port to dial.
	Addr string
	// Addrs is an optional ordered list of host:port candidates to try (for
	// example IPv4 then IPv6). When empty, Addr alone is used.
	Addrs []string
	// Self is our own host name, sent in Hello.
	Self    string
	Version string
	Cache   *Cache
	// Dial defaults to a net.Dialer with a 5 s timeout.
	Dial DialFunc
	// Authorize, when set, is called with the address that answered, before
	// anything is sent to it or read from it. A non-nil error refuses the
	// peer. The Manager sets it to the identity check for tailnet peers.
	Authorize func(ctx context.Context, remote net.Addr) error
	// Logger receives warnings and debug diagnostics; nil uses slog.Default().
	Logger *slog.Logger
}

// Subscriber keeps one fleet session to a peer alive and mirrors what it
// publishes into the cache.
type Subscriber struct {
	o SubscriberOptions

	// Timing, overridable by tests.
	backoffMin, backoffMax time.Duration
	pingEvery, deadAfter   time.Duration
	handshakeTimeout       time.Duration

	hf       HostFile
	lastRx   atomic.Int64 // unix nanoseconds of the last message received
	received map[string]bool
	budget   *mirrorBudget
	// warned remembers the limits already reported, so that a peer that keeps
	// exceeding one is logged once, not on every reconnect.
	warned map[string]bool
}

// NewSubscriber returns a Subscriber; call Run to start it.
func NewSubscriber(o SubscriberOptions) *Subscriber {
	if o.Dial == nil {
		o.Dial = defaultDial
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Subscriber{
		o:                o,
		backoffMin:       time.Second,
		backoffMax:       30 * time.Second,
		pingEvery:        2 * time.Second,
		deadAfter:        6 * time.Second,
		handshakeTimeout: 10 * time.Second,
	}
}

// Run connects, applies what the peer sends to the cache and reconnects with
// backoff (1 s doubling to 30 s) whenever the link fails. It returns when ctx
// ends. While the link is down the host's last panes stay in the cache,
// marked disconnected.
func (s *Subscriber) Run(ctx context.Context) error {
	if err := checkName("host", s.o.Host); err != nil {
		return err
	}
	// Start from what an earlier run left behind, if anything, so that the
	// last known panes stay visible while the first connection is made.
	if old, ok := s.o.Cache.readHost(s.o.Host); ok {
		s.hf = old
	}
	s.hf.Host, s.hf.Addr = s.o.Host, s.o.Addr
	s.hf.Connected = false
	if s.hf.Panes == nil {
		s.hf.Panes = []PaneJSON{}
	}

	backoff := s.backoffMin
	for ctx.Err() == nil {
		connected, err := s.session(ctx)
		if ctx.Err() != nil {
			s.markDown("")
			return ctx.Err()
		}
		s.markDown(err.Error())
		if connected {
			backoff = s.backoffMin
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		backoff = min(backoff*2, s.backoffMax)
	}
	return ctx.Err()
}

func (s *Subscriber) save() {
	if s.lastRx.Load() != 0 {
		s.hf.LastSeen = time.Unix(0, s.lastRx.Load()).Unix()
	}
	if err := s.o.Cache.WriteHost(&s.hf); err != nil {
		s.o.Logger.Warn("fleet: cannot write host file", "host", s.o.Host, "err", err)
	}
}

func (s *Subscriber) markDown(reason string) {
	s.hf.Connected = false
	s.hf.Error = reason
	s.save()
}

// session runs one connection until it fails. connected reports whether the
// handshake succeeded.
func (s *Subscriber) session(ctx context.Context) (connected bool, err error) {
	addrs := s.o.Addrs
	if len(addrs) == 0 {
		addrs = []string{s.o.Addr}
	}
	var nc net.Conn
	var dialed string
	for _, a := range addrs {
		dctx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
		nc, err = s.o.Dial(dctx, a)
		cancelDial()
		if err == nil {
			dialed = a
			break
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	if err != nil {
		return false, err
	}
	s.hf.Addr = dialed
	defer nc.Close()
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()

	// Whatever answered must be who we mean before it can write inventory or
	// mirror files that other tools trust.
	if s.o.Authorize != nil {
		actx, cancelAuth := context.WithTimeout(ctx, s.handshakeTimeout)
		err := s.o.Authorize(actx, nc.RemoteAddr())
		cancelAuth()
		if err != nil {
			if !s.warned["identity"] {
				s.warn("identity", "fleet: refusing peer that failed the identity check", "host", s.o.Host, "err", err)
			}
			return false, fmt.Errorf("refused: %w", err)
		}
	}

	c := wire.NewConn(nc)
	defer c.Close()
	_ = nc.SetDeadline(time.Now().Add(s.handshakeTimeout))
	ack, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindFleet, Host: s.o.Self, Version: s.o.Version})
	if err != nil {
		return false, err
	}
	_ = nc.SetDeadline(time.Time{})
	// Our own writes are only Pings, but a peer that stops reading must not
	// block them for ever.
	c.SetWriteTimeout(s.deadAfter)
	s.lastRx.Store(time.Now().UnixNano())

	s.hf.Connected, s.hf.Error = true, ""
	if ack.Version != "" {
		s.hf.Version = ack.Version
	}
	if ack.TmuxVersion != "" {
		s.hf.TmuxVersion = ack.TmuxVersion
	}
	if ack.OS != "" {
		s.hf.OS, s.hf.Arch = ack.OS, ack.Arch
	}
	s.save()
	s.received = map[string]bool{}
	s.budget = newMirrorBudget()

	var wg sync.WaitGroup
	pctx, cancelPing := context.WithCancel(ctx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.pinger(pctx, nc, c)
	}()
	defer func() {
		cancelPing()
		nc.Close()
		wg.Wait()
	}()

	for {
		_ = nc.SetReadDeadline(time.Now().Add(s.deadAfter))
		m, err := c.Read()
		if err != nil {
			if ctx.Err() != nil {
				return true, ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return true, fmt.Errorf("no data from %s for %s", s.o.Host, s.deadAfter)
			}
			return true, err
		}
		s.lastRx.Store(time.Now().UnixNano())
		s.apply(m)
	}
}

func (s *Subscriber) pinger(ctx context.Context, nc net.Conn, c *wire.Conn) {
	t := time.NewTicker(s.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := c.Write(&wire.Ping{T: time.Now().UnixNano()}); err != nil {
			// The reader notices the broken link; closing wakes it at once.
			nc.Close()
			return
		}
	}
}

func (s *Subscriber) apply(m wire.Message) {
	switch m := m.(type) {
	case *wire.Inventory:
		s.hf.Seq, s.hf.Time = m.Seq, m.Time
		s.hf.TmuxRunning = m.TmuxRunning
		s.hf.ActiveAt = m.ActiveAt
		s.hf.Panes = panesToJSON(m.Panes)
		if m.Version != "" {
			s.hf.Version = m.Version
		}
		if m.TmuxVersion != "" {
			s.hf.TmuxVersion = m.TmuxVersion
		}
		if m.OS != "" {
			s.hf.OS, s.hf.Arch = m.OS, m.Arch
		}
		s.save()
	case *wire.StateFile:
		s.applyFile(m)
	case *wire.Event:
		if m.Kind == wire.EventSynced && s.received != nil {
			s.o.Cache.pruneMirror(s.o.Host, s.received)
			s.received = nil
		}
	}
}

// warn logs once per key.
func (s *Subscriber) warn(key, msg string, args ...any) {
	if s.warned == nil {
		s.warned = map[string]bool{}
	}
	if s.warned[key] {
		return
	}
	s.warned[key] = true
	s.o.Logger.Warn(msg, args...)
}

func (s *Subscriber) applyFile(m *wire.StateFile) {
	var err error
	if m.Deleted {
		err = s.o.Cache.removeMirror(s.o.Host, m.Channel, m.Path)
		if s.budget != nil {
			s.budget.forget(m.Channel, m.Path)
		}
	} else {
		if s.budget != nil {
			if ok, why := s.budget.admit(m.Channel, m.Path, len(m.Data)); !ok {
				s.warn("mirror/"+m.Channel+"/"+why, "fleet: refusing mirrored file from peer",
					"host", s.o.Host, "channel", m.Channel, "path", m.Path, "reason", why)
				return
			}
		}
		err = s.o.Cache.writeMirror(s.o.Host, m.Channel, m.Path, m.Data, m.ModTime)
		if err == nil && s.received != nil {
			s.received[m.Channel+"/"+m.Path] = true
		}
	}
	if err != nil {
		if !m.Deleted && s.budget != nil {
			s.budget.forget(m.Channel, m.Path)
		}
		s.o.Logger.Warn("fleet: ignoring mirrored file", "host", s.o.Host, "channel", m.Channel, "path", m.Path, "err", err)
	}
}
