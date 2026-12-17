package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/wire"
)

// Timing, from the design: a caller must get an answer in about three seconds
// even when a peer hangs.
const (
	// peerTimeout bounds one call to a peer.
	peerTimeout = 2 * time.Second
	// forwardBudget bounds all calls to peers together, so that local
	// delivery, the last resort, still has time.
	forwardBudget = 2 * time.Second
	// sendTimeout bounds the notifier.
	sendTimeout = time.Second
	// DedupWindow is how long a notification key stays used.
	DedupWindow = 30 * time.Second
	// LookingWindow is how recent a client's input must be for the user to
	// count as looking at the pane.
	LookingWindow = 30 * time.Second
)

const (
	maxTitle = 200
	maxBody  = 2000
	maxKey   = 200
)

// Peer is another host of the fleet, as the cache last saw it.
type Peer struct {
	Host, Addr string
	Online     bool
	// ActiveAt is when the user last used the host; 0 when never or nobody
	// is attached.
	ActiveAt int64
}

// Options configure a Router.
type Options struct {
	// Self is this host's name.
	Self   string
	Config config.Notify
	Sender Sender
	// ActiveAt returns when the user last used this host.
	ActiveAt func() int64
	// Peers lists the other hosts.
	Peers func() []Peer
	// Clients lists this host's regular tmux clients.
	Clients func(ctx context.Context) ([]fleet.Client, error)
	// Forward sends params to the daemon at addr and returns its answer.
	Forward func(ctx context.Context, addr string, p wire.NotifyParams) (*wire.NotifyResult, error)
	// Now defaults to time.Now.
	Now func() time.Time
	Log *slog.Logger
}

// Router handles MethodNotify for one daemon.
type Router struct {
	o     Options
	dedup dedup
}

// NewRouter returns a Router.
func NewRouter(o Options) *Router {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.ActiveAt == nil {
		o.ActiveAt = func() int64 { return 0 }
	}
	if o.Peers == nil {
		o.Peers = func() []Peer { return nil }
	}
	if o.Config.Route == "" {
		o.Config.Route = config.RouteActive
	}
	if o.Config.AwayAfter == "" {
		o.Config.AwayAfter = config.DefaultAwayAfter
	}
	r := &Router{o: o}
	r.dedup.now = o.Now
	return r
}

// Handle shows or forwards one notification.
func (r *Router) Handle(ctx context.Context, p wire.NotifyParams) (*wire.NotifyResult, error) {
	p = r.clean(p)
	if p.Title == "" && p.Body == "" {
		return nil, errors.New("notification has no title or body")
	}
	if !r.dedup.claim(p.Key) {
		return &wire.NotifyResult{Status: wire.NotifyDuplicate, Host: r.o.Self}, nil
	}
	var res *wire.NotifyResult
	var err error
	if p.Route {
		res, err = r.route(ctx, p)
	} else {
		res, err = r.deliverLocal(ctx, p)
	}
	if err != nil || res.Status != wire.NotifyDelivered {
		// Nothing was shown, so a retry with the same key must get through.
		r.dedup.release(p.Key)
	}
	return res, err
}

func (r *Router) clean(p wire.NotifyParams) wire.NotifyParams {
	p.Title = truncate(strings.Map(oneLine, p.Title), maxTitle)
	p.Body = truncate(p.Body, maxBody)
	p.Key = truncate(p.Key, maxKey)
	if p.Host == "" {
		p.Host = r.o.Self
	}
	return p
}

func oneLine(r rune) rune {
	if unicode.IsControl(r) {
		return ' '
	}
	return r
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	rs := []rune(s)
	if len(rs) > n {
		rs = rs[:n]
	}
	return string(rs)
}

func (r *Router) isSelf(host string) bool { return strings.EqualFold(host, r.o.Self) }

// route decides where p goes and sends it there.
func (r *Router) route(ctx context.Context, p wire.NotifyParams) (*wire.NotifyResult, error) {
	switch r.o.Config.Route {
	case config.RouteLocal:
		return r.deliverLocal(ctx, p)
	case config.RouteAll:
		return r.deliverAll(ctx, p)
	}
	order := Plan(r.candidates(), r.o.Now(), r.o.Config.Away())
	forwardCtx, cancel := context.WithTimeout(ctx, forwardBudget)
	defer cancel()
	for _, c := range order {
		if c.Self {
			return r.deliverLocal(ctx, p)
		}
		res, err := r.forward(forwardCtx, c, p)
		if err == nil {
			return res, nil
		}
		r.o.Log.Warn("notification could not be sent to peer, trying the next", "peer", c.Host, "err", err)
	}
	return r.deliverLocal(ctx, p)
}

func (r *Router) forward(ctx context.Context, c Candidate, p wire.NotifyParams) (*wire.NotifyResult, error) {
	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	p.Route = false
	return r.o.Forward(ctx, c.Addr, p)
}

// deliverAll shows p on every online host. It succeeds if any host showed it.
func (r *Router) deliverAll(ctx context.Context, p wire.NotifyParams) (*wire.NotifyResult, error) {
	type outcome struct {
		res *wire.NotifyResult
		err error
	}
	peers := r.onlinePeers()
	out := make([]outcome, len(peers)+1)
	var wg sync.WaitGroup
	for i, peer := range peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i+1].res, out[i+1].err = r.forward(ctx, Candidate{Host: peer.Host, Addr: peer.Addr}, p)
		}()
	}
	out[0].res, out[0].err = r.deliverLocal(ctx, p)
	wg.Wait()
	var first *wire.NotifyResult
	var firstErr error
	for _, o := range out {
		switch {
		case o.err != nil:
			if firstErr == nil {
				firstErr = o.err
			}
		case o.res.Status == wire.NotifyDelivered:
			return o.res, nil
		case first == nil:
			first = o.res
		}
	}
	if first != nil {
		return first, nil
	}
	return nil, firstErr
}

// deliverLocal shows p on this host unless the user is looking at its pane.
func (r *Router) deliverLocal(ctx context.Context, p wire.NotifyParams) (*wire.NotifyResult, error) {
	if r.looking(ctx, p) {
		return &wire.NotifyResult{Status: wire.NotifySuppressed, Host: r.o.Self}, nil
	}
	title := p.Title
	if !r.isSelf(p.Host) {
		title = p.Host + ": " + title
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := r.o.Sender.Send(ctx, Notification{Title: title, Body: p.Body, Host: p.Host, Pane: p.Pane}); err != nil {
		return nil, fmt.Errorf("showing the notification on %s: %w", r.o.Self, err)
	}
	return &wire.NotifyResult{Status: wire.NotifyDelivered, Host: r.o.Self}, nil
}

// looking reports whether a client of this host's tmux that was used within
// LookingWindow shows the pane p is about: the pane itself, or a window that
// runs a telepane viewer of it.
func (r *Router) looking(ctx context.Context, p wire.NotifyParams) bool {
	if p.Pane == "" || r.o.Clients == nil {
		return false
	}
	clients, err := r.o.Clients(ctx)
	if err != nil {
		return false
	}
	cutoff := r.o.Now().Add(-LookingWindow).Unix()
	viewer := strings.ToLower(p.Host) + ":" + p.Pane
	for _, c := range clients {
		if c.Activity < cutoff {
			continue
		}
		if (r.isSelf(p.Host) && c.Pane == p.Pane) || strings.EqualFold(c.Target, viewer) {
			return true
		}
	}
	return false
}

func (r *Router) onlinePeers() []Peer {
	var out []Peer
	for _, p := range r.o.Peers() {
		if p.Online && p.Addr != "" && !r.isSelf(p.Host) {
			out = append(out, p)
		}
	}
	return out
}

func (r *Router) candidates() []Candidate {
	cands := []Candidate{{Host: r.o.Self, Self: true, ActiveAt: r.o.ActiveAt()}}
	for _, p := range r.onlinePeers() {
		cands = append(cands, Candidate{Host: p.Host, Addr: p.Addr, ActiveAt: p.ActiveAt})
	}
	return cands
}

// Candidate is a host a notification may be shown on.
type Candidate struct {
	Host, Addr string
	Self       bool
	ActiveAt   int64
}

// Plan returns the hosts to try, in order, for a notification that goes to the
// host the user used last. The most recently used host comes first, this host
// before a peer on a tie; hosts not used within away, or never, are left out.
// When no host qualifies the user is away and the answer is this host alone.
// This host is always the last resort.
func Plan(cands []Candidate, now time.Time, away time.Duration) []Candidate {
	sorted := append([]Candidate(nil), cands...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		switch {
		case a.ActiveAt != b.ActiveAt:
			return a.ActiveAt > b.ActiveAt
		case a.Self != b.Self:
			return a.Self
		}
		return a.Host < b.Host
	})
	cutoff := now.Add(-away).Unix()
	var plan []Candidate
	var self Candidate
	for _, c := range sorted {
		if c.Self {
			self = c
		}
		if c.ActiveAt > 0 && c.ActiveAt >= cutoff {
			plan = append(plan, c)
		}
	}
	for _, c := range plan {
		if c.Self {
			return plan
		}
	}
	return append(plan, self)
}

// dedup remembers the keys of recent notifications.
type dedup struct {
	now  func() time.Time
	mu   sync.Mutex
	seen map[string]time.Time
}

// claim reports whether key may be used now, and uses it. An empty key is
// always free.
func (d *dedup) claim(key string) bool {
	if key == "" {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	for k, t := range d.seen {
		if now.Sub(t) >= DedupWindow {
			delete(d.seen, k)
		}
	}
	if _, used := d.seen[key]; used {
		return false
	}
	if d.seen == nil {
		d.seen = map[string]time.Time{}
	}
	d.seen[key] = now
	return true
}

func (d *dedup) release(key string) {
	d.mu.Lock()
	delete(d.seen, key)
	d.mu.Unlock()
}
