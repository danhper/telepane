package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
)

// Timing of the pin registry, variables so that tests can shorten them; a
// registry copies them when it is created.
var (
	// pinCheckInterval is how often the janitor looks at the host while it
	// holds something: desk activity, panes that moved, failed restores.
	pinCheckInterval = time.Second
	// orphanInterval is how often the janitor looks for windows marked by this
	// daemon while it holds nothing.
	orphanInterval = 30 * time.Second
	// pinBackoff and pinBackoffMax bound the wait after a failed pin before a
	// holder's input may try again, and between attempts to restore a window.
	pinBackoff    = time.Second
	pinBackoffMax = 30 * time.Second
)

// Pins is the daemon-wide registry of window pins. It owns every pin this
// daemon makes. Attach sessions hold panes through it; it decides which
// windows are pinned, for which pane and at which size, and puts a window back
// as it was before the first pin once nobody holds it any more.
//
// The state is level-triggered: callers change what is wanted, and reconcile
// drives tmux towards it. A tmux call that fails or times out leaves the window
// marked as possibly pinned, and the janitor goroutine tries again, so an error
// never drops a pin on the floor.
//
// Policy when several holders share a window (two viewers on one pane, a
// viewer that reconnected before its old session timed out, two viewers on two
// panes of one window): the window is pinned for one holder at a time, the
// engaged holder that most recently attached or typed. Its pane is zoomed (if
// the window has other panes) and the window takes its size; the other holders
// show their pane at whatever size it has. A holder that leaves never undoes a
// pin for another; when the last engaged holder of a window leaves, the window
// is restored.
//
// When a regular client of any session the window is linked into types after
// the last viewer input in that window, every holder of the window is
// disengaged and the window restored: the desk has priority. Holders stay
// registered; a resize then only records the wanted size, and the next input
// from a holder engages it and pins again.
type Pins struct {
	r       tmuxctl.Runner
	owner   string
	log     *slog.Logger
	timeout time.Duration

	check, orphans, backoff, backoffMax time.Duration

	// op serialises all tmux work of the registry. It is a channel so that
	// waiting for it can be bounded.
	op chan struct{}

	mu      sync.Mutex
	holders map[*Holder]struct{}
	windows map[string]*pinWindow
	seq     uint64
	closed  bool

	kick       chan struct{}
	stopCtx    context.Context
	stopCancel context.CancelFunc
	done       chan struct{}
}

// pinWindow is a window this daemon may have pinned.
type pinWindow struct {
	saved tmuxctl.PinState // the window before the first pin
	// applied is the pin known to be in place; the zero value means none, or
	// that the outcome of the last command is unknown.
	applied  pinSpec
	failures int
	retryAt  time.Time
}

type pinSpec struct {
	pane       string
	cols, rows int
}

// Holder is one attach session's claim on its pane.
type Holder struct {
	p    *Pins
	pane string

	// Guarded by p.mu.
	cols, rows int
	engaged    bool
	seq        uint64 // order of the last engage or input that took the window
	touch      int64  // unix seconds of the last engage or input
	window     string // where the pane was last seen
	closed     bool
	backoff    time.Duration
	retryAt    time.Time
	err        error // why the last pin for this holder failed
}

// PinsOptions configures a registry.
type PinsOptions struct {
	// Runner runs tmux commands, usually the daemon's tmuxctl.Target.
	Runner tmuxctl.Runner
	// Owner identifies this daemon in the window option.
	Owner  string
	Logger *slog.Logger
	// Timeout bounds each tmux invocation; zero means tmuxTimeout.
	Timeout time.Duration
}

// NewPins creates a registry and starts its janitor. Close stops it.
func NewPins(o PinsOptions) *Pins {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Timeout <= 0 {
		o.Timeout = tmuxTimeout
	}
	stopCtx, stopCancel := context.WithCancel(context.Background())
	p := &Pins{
		r: o.Runner, owner: o.Owner, log: o.Logger, timeout: o.Timeout,
		check: pinCheckInterval, orphans: orphanInterval,
		backoff: pinBackoff, backoffMax: pinBackoffMax,
		op:         make(chan struct{}, 1),
		holders:    map[*Holder]struct{}{},
		windows:    map[string]*pinWindow{},
		kick:       make(chan struct{}, 1),
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
		done:       make(chan struct{}),
	}
	go p.janitor()
	return p
}

// Hold registers a holder for pane. It pins nothing until Acquire.
func (p *Pins) Hold(pane string) *Holder {
	h := &Holder{p: p, pane: pane}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		h.closed = true
	} else {
		p.holders[h] = struct{}{}
	}
	return h
}

// Acquire engages the holder and pins its pane to cols x rows, taking the
// window from any other holder. It returns the error of the pin, if it failed.
func (h *Holder) Acquire(ctx context.Context, cols, rows int) error {
	p := h.p
	p.mu.Lock()
	if h.closed {
		p.mu.Unlock()
		return nil
	}
	h.cols, h.rows = cols, rows
	p.engage(h)
	p.mu.Unlock()
	return h.settle(ctx)
}

// Input records that the viewer typed. A holder that is not engaged (it
// yielded to the desk, or was never pinned) engages again unless a failed pin
// asks it to wait; an engaged holder that is not the one the window is pinned
// for, or whose size differs from the pinned one, takes the window.
func (h *Holder) Input(ctx context.Context) error {
	p := h.p
	now := time.Now()
	p.mu.Lock()
	if h.closed {
		p.mu.Unlock()
		return nil
	}
	h.touch = now.Unix()
	switch {
	case !h.engaged:
		if now.Before(h.retryAt) {
			p.mu.Unlock()
			return nil
		}
		p.engage(h)
	case p.target(h.window) != h:
		p.engage(h)
	}
	w := p.windows[h.window]
	ok := w != nil && w.applied == h.spec()
	p.mu.Unlock()
	if ok {
		return nil
	}
	return h.settle(ctx)
}

// Resize records the viewer's size. The window follows it only while this
// holder is the one the window is pinned for; otherwise it applies when the
// holder next takes the window.
func (h *Holder) Resize(ctx context.Context, cols, rows int) error {
	p := h.p
	p.mu.Lock()
	h.cols, h.rows = cols, rows
	current := h.engaged && p.target(h.window) == h
	p.mu.Unlock()
	if !current {
		return nil
	}
	return h.settle(ctx)
}

// Release unregisters the holder. Its window is restored unless another
// holder still has it pinned. It does not depend on the caller's context and
// returns within a bounded time; whatever it cannot finish the janitor does.
func (h *Holder) Release() {
	p := h.p
	p.mu.Lock()
	if h.closed {
		p.mu.Unlock()
		return
	}
	h.closed, h.engaged = true, false
	delete(p.holders, h)
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*p.timeout)
	defer cancel()
	if p.lock(ctx) {
		p.reconcile(context.Background(), false)
		p.unlock()
	} else {
		wake(p.kick)
	}
}

// settle reconciles on behalf of h and reports h's pin error.
func (h *Holder) settle(ctx context.Context) error {
	p := h.p
	lctx, cancel := context.WithTimeout(ctx, 2*p.timeout)
	defer cancel()
	if !p.lock(lctx) {
		wake(p.kick)
		return nil
	}
	p.reconcile(context.Background(), false)
	p.unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	err := h.err
	h.err = nil
	return err
}

func (h *Holder) spec() pinSpec { return pinSpec{h.pane, h.cols, h.rows} }

// engage makes h the most recent holder to take its window. p.mu is held.
func (p *Pins) engage(h *Holder) {
	p.seq++
	h.seq, h.engaged, h.touch = p.seq, true, time.Now().Unix()
}

// target is the holder the window should be pinned for, or nil. p.mu is held.
func (p *Pins) target(window string) *Holder {
	if window == "" {
		return nil
	}
	var best *Holder
	for h := range p.holders {
		if h.engaged && h.window == window && (best == nil || h.seq > best.seq) {
			best = h
		}
	}
	return best
}

func (p *Pins) lock(ctx context.Context) bool {
	select {
	case p.op <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (p *Pins) unlock() { <-p.op }

func (p *Pins) tmuxCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, p.timeout)
}

// reconcile drives tmux towards the wanted state. The op lock is held. With
// force, backoff is ignored (shutdown).
func (p *Pins) reconcile(parent context.Context, force bool) {
	// Each pass settles every window once; a pass can change what is wanted
	// (a pin fails, a pane turns out to have moved), so a few passes run.
	for range 4 {
		if parent.Err() != nil || !p.pass(parent, force) {
			return
		}
	}
}

// pass makes one attempt at every window and reports whether another pass is
// needed.
func (p *Pins) pass(parent context.Context, force bool) (again bool) {
	now := time.Now()
	p.mu.Lock()
	// Holders that have not been placed yet are pinned first, which finds
	// their window.
	var unplaced []*Holder
	for h := range p.holders {
		if h.engaged && h.window == "" {
			unplaced = append(unplaced, h)
		}
	}
	type job struct {
		window string
		h      *Holder
		spec   pinSpec
	}
	var jobs []job
	seen := map[string]bool{}
	for h := range p.holders {
		if !h.engaged || h.window == "" || seen[h.window] {
			continue
		}
		seen[h.window] = true
		t := p.target(h.window)
		if w := p.windows[h.window]; w == nil || w.applied != t.spec() {
			jobs = append(jobs, job{h.window, t, t.spec()})
		}
	}
	for id, w := range p.windows {
		if !seen[id] && (force || !now.Before(w.retryAt)) {
			jobs = append(jobs, job{window: id})
		}
	}
	p.mu.Unlock()

	for _, h := range unplaced {
		p.mu.Lock()
		s := h.spec()
		p.mu.Unlock()
		p.pin(parent, h, "", s)
		again = true
	}
	for _, j := range jobs {
		if j.h != nil {
			again = p.pin(parent, j.h, j.window, j.spec) || again
		} else {
			p.release(parent, j.window)
		}
	}
	return again
}

// pin pins window for h at spec. window is empty when h's window is not known
// yet. It reports whether the wanted state changed.
func (p *Pins) pin(parent context.Context, h *Holder, window string, spec pinSpec) (changed bool) {
	ctx, cancel := p.tmuxCtx(parent)
	info, err := tmuxctl.ReadWindow(ctx, p.r, spec.pane)
	cancel()
	if err != nil {
		p.pinFailed(h, err)
		return true
	}
	p.mu.Lock()
	if info.ID != window {
		// First placement, or the pane moved to another window: the old
		// window loses this holder and is restored by the next pass unless
		// another holder wants it.
		h.window = info.ID
		p.mu.Unlock()
		return true
	}
	w := p.windows[window]
	if w == nil {
		w = &pinWindow{saved: info.State(p.owner)}
		p.windows[window] = w
	}
	// From here on the window may be pinned whatever the outcome.
	w.applied = pinSpec{}
	saved := w.saved
	p.mu.Unlock()

	ctx, cancel = p.tmuxCtx(parent)
	err = tmuxctl.ApplyPin(ctx, p.r, info, saved, spec.pane, spec.cols, spec.rows)
	cancel()
	if err != nil {
		p.pinFailed(h, err)
		return true
	}
	p.mu.Lock()
	w.applied, w.failures, w.retryAt = spec, 0, time.Time{}
	h.backoff, h.err = 0, nil
	p.mu.Unlock()
	return false
}

// pinFailed disengages h and makes its input wait before trying again, so a
// pin that keeps failing does not zoom and restore the window on every key.
// The window, if it was touched, is restored by the next pass.
func (p *Pins) pinFailed(h *Holder, err error) {
	p.log.Warn("pinning the pane failed", "pane", h.pane, "err", err)
	p.mu.Lock()
	defer p.mu.Unlock()
	h.engaged = false
	h.backoff = min(max(2*h.backoff, p.backoff), p.backoffMax)
	h.retryAt = time.Now().Add(h.backoff)
	h.err = err
}

// release puts window back as it was before the first pin.
func (p *Pins) release(parent context.Context, window string) {
	p.mu.Lock()
	w := p.windows[window]
	if w == nil {
		p.mu.Unlock()
		return
	}
	w.applied = pinSpec{}
	saved := w.saved
	p.mu.Unlock()

	ctx, cancel := p.tmuxCtx(parent)
	err := tmuxctl.ReleasePin(ctx, p.r, saved)
	cancel()
	if err != nil && serverGone(err) {
		err = nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		// A holder may have engaged on this window meanwhile; it is pinned
		// again by the next pass, from a fresh reading of the window.
		delete(p.windows, window)
		return
	}
	w.failures++
	w.retryAt = time.Now().Add(min(p.backoff<<min(w.failures-1, 10), p.backoffMax))
	p.log.Warn("restoring a window failed, will try again", "window", window, "err", err, "failures", w.failures)
}

// serverGone reports whether err says that there is no tmux server, in which
// case there is no window to restore.
func serverGone(err error) bool {
	s := err.Error()
	return strings.Contains(s, "no server running") || strings.Contains(s, "error connecting to")
}

// janitor retries what failed, follows panes that moved, yields windows to
// the desk and releases windows marked by this daemon that nobody holds.
func (p *Pins) janitor() {
	defer close(p.done)
	tick := time.NewTicker(p.check)
	defer tick.Stop()
	var lastScan time.Time
	for {
		select {
		case <-p.stopCtx.Done():
			return
		case <-p.kick:
			if !p.lock(p.stopCtx) {
				return
			}
			p.reconcile(p.stopCtx, false)
			p.unlock()
		case <-tick.C:
			p.mu.Lock()
			idle := len(p.holders) == 0 && len(p.windows) == 0
			p.mu.Unlock()
			if idle && time.Since(lastScan) < p.orphans {
				continue
			}
			lastScan = time.Now()
			if !p.lock(p.stopCtx) {
				return
			}
			p.scan(p.stopCtx)
			p.reconcile(p.stopCtx, false)
			p.unlock()
		}
	}
}

// scan reads the host and updates the wanted state from it. The op lock is
// held.
func (p *Pins) scan(parent context.Context) {
	ctx, cancel := p.tmuxCtx(parent)
	hs, err := tmuxctl.ReadHostState(ctx, p.r)
	cancel()
	if err != nil {
		if serverGone(err) {
			p.mu.Lock()
			clear(p.windows)
			p.mu.Unlock()
		} else {
			p.log.Debug("reading the host for pins failed", "err", err)
		}
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for h := range p.holders {
		if w, ok := hs.PaneWindow[h.pane]; ok {
			h.window = w
		}
	}
	for id, w := range p.windows {
		if w.applied == (pinSpec{}) {
			continue
		}
		var touch int64
		for h := range p.holders {
			if h.window == id && h.touch > touch {
				touch = h.touch
			}
		}
		if hs.DeskActivity(id) > touch {
			p.log.Debug("yielding a window to a client of the host", "window", id)
			for h := range p.holders {
				if h.window == id {
					h.engaged = false
				}
			}
			continue
		}
		if hs.WindowPanes[id] > 1 && !hs.WindowZoomed[id] {
			// Another pane was split into this window after we pinned it while
			// it had only one pane: re-apply so the held pane is zoomed.
			w.applied = pinSpec{}
		}
	}
	for id, raw := range hs.Pins {
		if p.windows[id] != nil {
			continue
		}
		if st, ok := tmuxctl.ParsePinState(raw); ok && st.Owner == p.owner && st.Window == id {
			// Marked by this daemon but not known to the registry: a pin
			// command that ran after it timed out. Restoring it, or pinning it
			// again if a holder wants it, starts from the saved state.
			p.windows[id] = &pinWindow{saved: st}
		}
	}
}

// Close disengages every holder, restores every window this registry pinned
// and stops the janitor. It gives up when ctx ends; SweepPins at the next
// start is the last line of defence.
func (p *Pins) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	for h := range p.holders {
		h.engaged, h.closed = false, true
	}
	clear(p.holders)
	p.mu.Unlock()
	p.stopCancel()
	select {
	case <-p.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if !p.lock(ctx) {
		return ctx.Err()
	}
	defer p.unlock()
	for {
		p.reconcile(ctx, true)
		p.mu.Lock()
		n := len(p.windows)
		p.mu.Unlock()
		if n == 0 {
			return nil
		}
		t := time.NewTimer(p.backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return errors.New("server: some windows could not be restored")
		case <-t.C:
		}
	}
}
