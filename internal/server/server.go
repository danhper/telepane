// Package server is the telepane daemon: it listens for other machines,
// decides who may talk to it, and hands each connection to the code that
// serves its kind of session.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/notify"
	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/wire"
)

// listenControl, when set, adjusts the listening socket before it is bound.
// Tests use it to shrink socket buffers, which accepted connections inherit.
var listenControl func(network, address string, c syscall.RawConn) error

// Timing, variables so that tests can shorten them.
var (
	// helloTimeout bounds how long a new connection may take to send its
	// Hello (and be authorized) before it is dropped.
	helloTimeout = 5 * time.Second
	// retryEvery is how often Run retries while Tailscale is not ready.
	retryEvery = 5 * time.Second
	// shutdownWait bounds how long Run waits for handlers after ctx ends.
	shutdownWait = 5 * time.Second
)

// serveAttach is replaceable so that tests can observe the dispatch.
var serveAttach = ServeAttach

// Options configures a Server.
type Options struct {
	Config *config.Config
	Target tmuxctl.Target
	// Network may be nil only with NoAuth.
	Network tailnet.Network
	// ListenAddr is "host:port". Empty means this host's first tailnet IPv4
	// address and Config.Listen.Port.
	ListenAddr string
	// NoAuth skips caller identification. It is allowed only when ListenAddr
	// is a loopback address.
	NoAuth bool
	// Host names this daemon when NoAuth is set, since there is no tailnet to
	// ask. Default: the short OS host name.
	Host    string
	Version string
	// Install adjusts install-binary; tests replace its parts.
	Install InstallOptions
	// Sender shows notifications. Default: the platform's notifier, or the
	// configured notify.command.
	Sender notify.Sender
	// RuntimeDir is the fleet cache root.
	RuntimeDir string
	// Home is the user's home directory, which teleport uses to translate
	// paths between machines. Default: the real one.
	Home string
	// Logger defaults to one that discards everything.
	Logger *slog.Logger
	// Clipboard receives the images viewers paste (put-image). nil means
	// this host has no clipboard to put them on: they are only stored.
	Clipboard ImageClipboard
}

// Server is the daemon.
type Server struct {
	o     Options
	log   *slog.Logger
	owner string
	ready chan struct{}
	cache *fleet.Cache
	self  tailnet.Peer
	host  string
	tmuxV string

	addrMu sync.Mutex
	addr   net.Addr

	pub  *fleet.Publisher
	pins *Pins
	// notifier is set before Ready is closed.
	notifier *notify.Router

	lim limiter

	// uploading is the size of the images being uploaded, all connections
	// together.
	uploading atomic.Int64
	instMu    sync.Mutex
	// tpMu serializes the teleport requests: they share files on disk.
	tpMu sync.Mutex
	up   *upload
	// stop ends Run; it is set while Run is running. restarting records that
	// it was asked to by install-binary. stopped is closed when Run ends.
	stop       context.CancelFunc
	restarting atomic.Bool
	stopped    chan struct{}

	connMu  sync.Mutex
	conns   map[net.Conn]struct{}
	closing bool
	wg      sync.WaitGroup
}

// New validates o and returns a Server; call Run to start it.
func New(o Options) (*Server, error) {
	if o.Config == nil {
		o.Config = config.Default()
	}
	if o.NoAuth {
		if o.ListenAddr == "" || !isLoopback(o.ListenAddr) {
			return nil, errors.New("server: running without authentication is allowed only on a loopback address")
		}
	} else if o.Network == nil {
		return nil, errors.New("server: a tailnet is required unless authentication is off")
	}
	if o.RuntimeDir == "" {
		return nil, errors.New("server: no runtime directory")
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Server{
		o:       o,
		log:     log,
		owner:   fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano()),
		ready:   make(chan struct{}),
		cache:   &fleet.Cache{Dir: o.RuntimeDir},
		conns:   map[net.Conn]struct{}{},
		stop:    func() {},
		stopped: make(chan struct{}),
	}, nil
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// Ready is closed once the server is listening.
func (s *Server) Ready() <-chan struct{} { return s.ready }

// Addr returns the listen address. It is valid after Ready is closed.
func (s *Server) Addr() net.Addr {
	s.addrMu.Lock()
	defer s.addrMu.Unlock()
	return s.addr
}

// pinOwnerAlive reports whether a pin's owner string belongs to this daemon or
// another live process owned by the same user, so a restarting daemon does not
// sweep active pins held by a sibling daemon.
func pinOwnerAlive(owner, self string) bool {
	if owner == self {
		return true
	}
	pidStr, _, ok := strings.Cut(owner, "-")
	if !ok {
		return false
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 1 || pid == os.Getpid() {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

// ShortHostname returns the lower-case OS host name up to its first dot.
func ShortHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "localhost"
	}
	h, _, _ = strings.Cut(h, ".")
	return strings.ToLower(h)
}

// Run serves until ctx ends or a fatal error occurs. It returns ErrRestart
// when a new binary was installed over this one with install-binary.
func (s *Server) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.stop = cancel
	defer close(s.stopped)
	defer s.dropUpload()
	err := s.run(ctx)
	if err == nil && s.restarting.Load() {
		return ErrRestart
	}
	return err
}

func (s *Server) run(ctx context.Context) error {
	v, err := s.o.Target.Version(ctx)
	switch {
	case errors.Is(err, tmuxctl.ErrNoTmux):
		return fmt.Errorf("tmux not found: install tmux %d.%d or newer", tmuxctl.MinMajor, tmuxctl.MinMinor)
	case err != nil:
		return err
	case !v.Supported():
		return fmt.Errorf("found tmux %s, need %d.%d or newer", v, tmuxctl.MinMajor, tmuxctl.MinMinor)
	}
	s.tmuxV = v.String()

	if s.o.NoAuth {
		s.host = s.o.Host
		if s.host == "" {
			s.host = ShortHostname()
		}
	} else {
		self, err := s.waitSelf(ctx)
		if err != nil {
			return nil // ctx ended
		}
		s.self = self
		s.host = self.Name
	}

	ln, err := s.listen(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer ln.Close()

	if err := os.MkdirAll(s.o.RuntimeDir, 0o700); err != nil {
		return fmt.Errorf("runtime directory: %w", err)
	}
	released, err := tmuxctl.SweepPins(ctx, s.o.Target, func(owner string) bool { return pinOwnerAlive(owner, s.owner) })
	if err != nil {
		s.log.Warn("could not release stale window pins", "err", err)
	} else if released > 0 {
		s.log.Info("released stale window pins", "count", released)
	}
	s.pins = NewPins(PinsOptions{Runner: s.o.Target, Owner: s.owner, Logger: s.log})
	// Runs after every handler has been waited for: whatever sessions could
	// not restore themselves is restored here.
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
		defer cancel()
		if err := s.pins.Close(cctx); err != nil {
			s.log.Warn("could not restore every pinned window", "err", err)
		}
	}()

	s.pub = fleet.NewPublisher(fleet.PublisherOptions{
		Host: s.host, Version: s.o.Version, Target: s.o.Target,
		Options: s.o.Config.Inventory.Options, Mirrors: s.o.Config.Mirror,
		Logger: s.log,
	})
	s.notifier = s.newNotifier()
	mgr := fleet.NewManager(fleet.ManagerOptions{
		Network:  s.o.Network,
		Discover: s.o.Config.Peers.Discover && s.o.Network != nil,
		Hosts:    s.o.Config.Peers.Hosts,
		Port:     s.o.Config.Listen.Port,
		Self:     s.host,
		Version:  s.o.Version,
		Cache:    s.cache,
		Logger:   s.log,
		// Peers the daemon dials must pass the same identity rule as callers.
		AllowLogins: s.o.Config.Peers.AllowUsers,
		AllowTags:   s.o.Config.Peers.AllowTags,
	})
	var bg sync.WaitGroup
	bctx, cancelBg := context.WithCancel(ctx)
	defer func() {
		cancelBg()
		bg.Wait()
	}()
	bg.Add(2)
	go func() { defer bg.Done(); _ = s.pub.Run(bctx) }()
	go func() { defer bg.Done(); _ = mgr.Run(bctx) }()

	s.addrMu.Lock()
	s.addr = ln.Addr()
	s.addrMu.Unlock()
	close(s.ready)

	// Unblock Accept and every handler when ctx ends.
	go func() {
		<-ctx.Done()
		ln.Close()
		s.closeAll()
	}()

	for {
		nc, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			s.closeAll()
			s.waitHandlers()
			return fmt.Errorf("accept: %w", err)
		}
		// Connections are counted here, in the order they are accepted, and
		// one over a cap is closed without a goroutine or a reply.
		release, ok := s.lim.admit(nc.RemoteAddr())
		if !ok {
			s.log.Debug("too many connections, dropping", "remote", nc.RemoteAddr().String())
			nc.Close()
			continue
		}
		if !s.track(nc) {
			release()
			nc.Close()
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.untrack(nc)
			defer release()
			s.handle(ctx, nc)
		}()
	}
	s.closeAll()
	s.waitHandlers()
	return nil
}

// waitSelf asks Tailscale who we are until it answers.
func (s *Server) waitSelf(ctx context.Context) (tailnet.Peer, error) {
	for attempt := 0; ; attempt++ {
		self, err := s.o.Network.Self(ctx)
		if err == nil {
			return self, nil
		}
		if attempt%12 == 0 {
			s.log.Warn("tailscale is not ready, will keep trying", "err", err)
		}
		if !sleep(ctx, retryEvery) {
			return tailnet.Peer{}, ctx.Err()
		}
	}
}

// listen binds the listen address, retrying while the tailnet address does
// not exist yet.
func (s *Server) listen(ctx context.Context) (net.Listener, error) {
	explicit := s.o.ListenAddr != ""
	if !explicit && s.o.Config.Listen.Addr != "" {
		s.o.ListenAddr = net.JoinHostPort(s.o.Config.Listen.Addr, strconv.Itoa(s.o.Config.Listen.Port))
		explicit = true
	}
	for attempt := 0; ; attempt++ {
		addr := s.o.ListenAddr
		if !explicit {
			ip, ok := tailnet.PrimaryAddr(s.self.Addrs)
			if !ok {
				return nil, errors.New("this host has no tailnet address")
			}
			addr = net.JoinHostPort(ip.String(), strconv.Itoa(s.o.Config.Listen.Port))
		}
		lc := net.ListenConfig{Control: listenControl}
		ln, err := lc.Listen(ctx, "tcp", addr)
		if err == nil {
			return ln, nil
		}
		if explicit && s.o.NoAuth {
			return nil, err
		}
		if attempt%12 == 0 {
			s.log.Warn("cannot listen yet, will keep trying", "addr", addr, "err", err)
		}
		if !sleep(ctx, retryEvery) {
			return nil, ctx.Err()
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Server) track(c net.Conn) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.closing {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Server) untrack(c net.Conn) {
	c.Close()
	s.connMu.Lock()
	delete(s.conns, c)
	s.connMu.Unlock()
}

func (s *Server) closeAll() {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.closing = true
	for c := range s.conns {
		c.Close()
	}
}

func (s *Server) waitHandlers() {
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(shutdownWait):
		s.log.Warn("some sessions did not stop in time")
	}
}

// ack returns the HelloAck fields every reply carries.
func (s *Server) ack() *wire.HelloAck {
	return &wire.HelloAck{Host: s.host, Version: s.o.Version, TmuxVersion: s.tmuxV, OS: runtime.GOOS, Arch: runtime.GOARCH}
}

func (s *Server) handle(ctx context.Context, nc net.Conn) {
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}
	remote := nc.RemoteAddr()
	log := s.log.With("remote", remote.String())
	c := wire.NewConn(nc)
	defer c.Close()

	_ = nc.SetDeadline(time.Now().Add(helloTimeout))
	// Identify the caller before reading anything it sent, so that a stranger
	// cannot make the daemon parse or allocate for its messages.
	if !s.o.NoAuth {
		if !s.lim.beginAuth() {
			log.Debug("too many identity lookups, dropping")
			return
		}
		actx, cancel := context.WithTimeout(ctx, helloTimeout)
		err := tailnet.Authorize(actx, s.lim.identities(s.o.Network), s.self, remote, s.o.Config.Peers.AllowUsers, s.o.Config.Peers.AllowTags)
		cancel()
		s.lim.endAuth()
		if err != nil {
			log.Warn("caller refused", "err", err)
			_ = wire.Reject(c, s.ack(), "not authorized")
			return
		}
	}
	hello, err := wire.ReadHello(c)
	if err != nil {
		log.Debug("no hello", "err", err)
		return
	}
	if hello.Proto != wire.ProtoVersion {
		_ = wire.Reject(c, s.ack(), fmt.Sprintf("unsupported protocol version %d, this daemon speaks %d", hello.Proto, wire.ProtoVersion))
		return
	}
	_ = nc.SetDeadline(time.Time{})
	// From here on every write is bounded, whatever the session kind.
	c.SetWriteTimeout(writeTimeout)

	switch hello.Kind {
	case wire.KindFleet:
		if err := wire.Accept(c, hello, s.ack()); err != nil {
			return
		}
		_ = s.pub.Serve(ctx, c)
	case wire.KindAttach:
		err := serveAttach(ctx, c, hello, AttachOptions{
			Target: s.o.Target, Host: s.host, Version: s.o.Version,
			TmuxVersion: s.tmuxV, Owner: s.owner, Pins: s.pins, Logger: s.log,
		})
		if err != nil && ctx.Err() == nil {
			log.Info("attach session ended", "err", err)
		}
	case wire.KindRPC:
		if err := wire.Accept(c, hello, s.ack()); err != nil {
			return
		}
		s.serveRPC(ctx, c, log)
	default:
		_ = wire.Reject(c, s.ack(), fmt.Sprintf("unknown session kind %q", hello.Kind))
	}
}
