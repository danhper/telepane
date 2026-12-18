package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/wire"
)

// Timing of an attach session. They are variables so that tests can shorten
// them; a session copies them when it starts.
var (
	// settleDelay lets a burst of output become one frame.
	settleDelay = 2 * time.Millisecond
	// fallbackInterval is how often the pane is captured although tmux
	// reported nothing, in case a notification was missed.
	fallbackInterval = time.Second
	// syncRetry and syncMax bound how long a capture is deferred while the
	// program is in the middle of a synchronized update.
	syncRetry = 20 * time.Millisecond
	syncMax   = 150 * time.Millisecond
	// silenceTimeout ends a session whose viewer sent nothing for this long.
	silenceTimeout = 15 * time.Second
	// tmuxTimeout bounds every tmux call so a stuck tmux cannot hang a session.
	tmuxTimeout = 2 * time.Second
)

const (
	minAttachSize = 2
	maxAttachSize = 1000
	// maxInputBatch bounds the bytes sent to tmux in one call so that a flood
	// of input cannot keep the frame loop from capturing.
	maxInputBatch = 32 << 10
	// maxCaptureFailures ends a session whose pane cannot be captured.
	maxCaptureFailures = 10
	failureBackoff     = 100 * time.Millisecond
	// historyRetry is how soon the history is read again after a read that
	// could not be used.
	historyRetry = 20 * time.Millisecond
	// referenceRefresh is how old the last frame of no size may be before
	// another is sent, while history is being sent.
	referenceRefresh = time.Second
)

// maxQueuedInput bounds the input a session holds before it stops reading
// from the viewer. It is a variable so that tests can shorten it.
var maxQueuedInput = 1 << 20

var paneIDRE = regexp.MustCompile(`^%[0-9]+$`)

// AttachOptions is what an attach session needs from the daemon.
type AttachOptions struct {
	Target tmuxctl.Target
	// Host, Version and TmuxVersion are reported in the HelloAck.
	Host        string
	Version     string
	TmuxVersion string
	// Owner identifies this daemon instance in window pins, so that a later
	// instance can release pins this one left behind.
	Owner string
	// Pins is the daemon's pin registry. When nil the session makes its own,
	// which it closes when it ends.
	Pins   *Pins
	Logger *slog.Logger
}

// ServeAttach runs one attach session on conn, whose Hello has already been
// read. It checks the pane, completes the handshake with wire.Accept or
// wire.Reject, and returns when the viewer disconnects, the pane goes away or
// ctx ends.
//
// It does not close the connection. The caller must close the underlying
// connection once ServeAttach returns, and when ctx ends: goroutines that are
// blocked reading or writing it only exit then.
func ServeAttach(ctx context.Context, conn *wire.Conn, hello *wire.Hello, o AttachOptions) error {
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ack := &wire.HelloAck{Host: o.Host, Version: o.Version, TmuxVersion: o.TmuxVersion, OS: runtime.GOOS, Arch: runtime.GOARCH}
	reject := func(err error, reason string) error {
		if werr := wire.Reject(conn, ack, reason); werr != nil {
			log.Debug("reject not delivered", "err", werr)
		}
		return err
	}

	p := hello.Attach
	switch {
	case p == nil:
		return reject(errors.New("attach: hello has no attach parameters"), "the request names no pane")
	case !paneIDRE.MatchString(p.Pane):
		return reject(fmt.Errorf("attach: malformed pane id %q", p.Pane), fmt.Sprintf("malformed pane id %q (want %%<number>)", p.Pane))
	case p.Cols < minAttachSize || p.Cols > maxAttachSize || p.Rows < minAttachSize || p.Rows > maxAttachSize:
		return reject(fmt.Errorf("attach: bad size %dx%d", p.Cols, p.Rows),
			fmt.Sprintf("bad terminal size %dx%d (each side must be %d..%d)", p.Cols, p.Rows, minAttachSize, maxAttachSize))
	}

	callCtx, cancel := context.WithTimeout(ctx, tmuxTimeout)
	sessionID, err := tmuxctl.SessionOf(callCtx, o.Target, p.Pane)
	cancel()
	if err != nil {
		if errors.Is(err, tmuxctl.ErrNoPane) {
			return reject(err, "no such pane "+p.Pane)
		}
		return reject(err, "tmux is not available on this host: "+err.Error())
	}

	// The control client is started before the ack so that a failure can still
	// be reported as a rejection.
	attachCtx, cancel := context.WithTimeout(ctx, 2*tmuxTimeout)
	ctl, err := tmuxctl.Attach(attachCtx, o.Target, sessionID)
	cancel()
	if err != nil {
		return reject(err, "cannot attach to the tmux session: "+err.Error())
	}

	pins := o.Pins
	if pins == nil {
		pins = NewPins(PinsOptions{Runner: o.Target, Owner: o.Owner, Logger: log})
		defer func() {
			cctx, cancel := context.WithTimeout(context.Background(), 4*tmuxTimeout)
			defer cancel()
			_ = pins.Close(cctx)
		}()
	}

	ack.Scrollback = p.Scrollback > 0
	if err := wire.Accept(conn, hello, ack); err != nil {
		_ = ctl.Close()
		return err
	}

	s := &session{
		ctx:       ctx,
		conn:      conn,
		ctl:       ctl,
		sessionID: sessionID,
		started:   time.Now(),
		o:         o,
		log:       log.With("pane", p.Pane),
		pane:      p.Pane,
		readOnly:  p.ReadOnly,
		pacer:     newPacer(),
		stop:      make(chan struct{}),
		inWake:    make(chan struct{}, 1),
		inRoom:    make(chan struct{}, 1),
		sizeWake:  make(chan struct{}, 1),
		ackWake:   make(chan struct{}, 1),
		readErr:   make(chan error, 1),
		wantCols:  p.Cols,
		wantRows:  p.Rows,
		settle:    settleDelay,
		fallback:  fallbackInterval,
		syncRetry: syncRetry,
		syncMax:   syncMax,
		silence:   silenceTimeout,
		tmuxTO:    tmuxTimeout,
	}
	defer func() { _ = s.ctl.Close() }()
	if p.Scrollback > 0 {
		s.sb = newScrollback(p.Scrollback)
		defer s.sb.close()
	}
	s.timer = time.NewTimer(time.Hour)
	s.timer.Stop()
	s.outputCh = ctl.Output(p.Pane)
	s.signals = ctl.Signals(p.Pane)

	if !s.readOnly {
		s.hold = pins.Hold(p.Pane)
		// The registry restores the window with its own contexts and one-shot
		// commands: ctx may be cancelled and the control client gone by now.
		defer s.hold.Release()
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		s.readLoop()
	}()
	defer func() {
		close(s.stop)
		if s.conn.CancelRead() {
			<-readDone
		}
	}()
	if s.hold != nil {
		s.pinned(s.hold.Acquire(ctx, p.Cols, p.Rows))
	}
	return s.run()
}

// endSession asks run to tell the viewer why the session ended and return nil.
type endSession struct{ text string }

func (e *endSession) Error() string { return "session ended: " + e.text }

// session is the state of one attach session. Everything except the fields in
// the first block is owned by the goroutine that runs the frame loop.
type session struct {
	ctx       context.Context
	conn      *wire.Conn
	ctl       *tmuxctl.Control
	sessionID string
	started   time.Time
	o         AttachOptions
	log       *slog.Logger
	pane      string
	readOnly  bool

	settle, fallback, syncRetry, syncMax, silence, tmuxTO time.Duration

	// Written by the reader goroutine.
	stop     chan struct{} // closed when ServeAttach returns
	mu       sync.Mutex
	inQueue  []wire.Input
	inBytes  int
	inRoom   chan struct{}
	wantCols int
	wantRows int
	sizeNew  bool
	resized  bool // the viewer's terminal changed size
	inWake   chan struct{}
	sizeWake chan struct{}
	ackWake  chan struct{}
	readErr  chan error
	sentMax  atomic.Uint64 // highest frame id written by the frame loop
	ackMax   atomic.Uint64
	lastRecv atomic.Int64 // monotonic nanoseconds since started

	// Frame loop state.
	pacer      *pacer
	hold       *Holder // nil for a read-only session
	pinNoticed bool
	delivered  uint64
	nextID     uint64
	last       *frame.State
	want       bool // a capture is wanted
	deferred   bool // the wanted capture is waiting for a synchronized update
	syncSince  time.Time
	blockedAck bool // the pacer waits for an acknowledgement
	at         time.Time
	timer      *time.Timer
	timerC     <-chan time.Time
	failures   int
	outputCh   <-chan struct{}
	// signals delivers the pane's bells and clipboard writes.
	signals <-chan tmuxctl.Signal
	// sb syncs the viewer's scrollback; nil when the viewer wants none.
	sb *scrollback
	// histWait reports that history is left to send once the frame that
	// carries the previous batch is acknowledged.
	histWait bool
	// typed is when the viewer's input was last passed to the pane.
	typed time.Time
	// bareID is the unacknowledged empty frame sent to learn the link's
	// round trip, zero when there is none.
	bareID uint64
	// histDue reports that the attempt timer is armed for history alone: no
	// capture of the screen is wanted, so a trigger still schedules one at
	// once instead of waiting for it.
	histDue bool
}

// readLoop reads the viewer's messages. It touches only the session's
// mutex-guarded fields and channels, never tmux, and gives up as soon as the
// session is over.
func (s *session) readLoop() {
	fail := func(err error) {
		select {
		case s.readErr <- err:
		default:
		}
	}
	for {
		m, err := s.conn.Read()
		if err != nil {
			fail(err)
			return
		}
		s.lastRecv.Store(int64(time.Since(s.started)))
		select {
		case <-s.stop:
			return
		default:
		}
		switch m := m.(type) {
		case *wire.Input:
			if s.readOnly {
				continue
			}
			if !s.queueInput(m) {
				return
			}
		case *wire.Resize:
			if m.Cols < minAttachSize || m.Cols > maxAttachSize ||
				m.Rows < minAttachSize || m.Rows > maxAttachSize {
				continue
			}
			s.mu.Lock()
			// A read-only viewer does not size the pane, but its terminal
			// rearranged its scrollback all the same.
			s.resized = true
			if !s.readOnly {
				s.wantCols, s.wantRows, s.sizeNew = m.Cols, m.Rows, true
			}
			s.mu.Unlock()
			wake(s.sizeWake)
		case *wire.Ack:
			sent := s.sentMax.Load()
			if m.Frame == 0 || m.Frame > sent {
				continue
			}
			for {
				cur := s.ackMax.Load()
				if m.Frame <= cur || s.ackMax.CompareAndSwap(cur, m.Frame) {
					break
				}
			}
			wake(s.ackWake)
		case *wire.Ping:
			if err := s.conn.Write(&wire.Pong{T: m.T}); err != nil {
				fail(err)
				return
			}
		}
	}
}

// queueInput adds m to the input queue, waiting while the queue is full so
// that a viewer sending faster than tmux takes input is slowed down instead of
// growing the daemon. It returns false when the session ended meanwhile.
func (s *session) queueInput(m *wire.Input) bool {
	for {
		s.mu.Lock()
		if len(s.inQueue) == 0 || s.inBytes+len(m.Data) <= maxQueuedInput {
			s.inQueue = append(s.inQueue, *m)
			s.inBytes += len(m.Data)
			s.mu.Unlock()
			wake(s.inWake)
			return true
		}
		s.mu.Unlock()
		select {
		case <-s.inRoom:
		case <-s.stop:
			return false
		}
	}
}

func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// run is the frame loop. It returns nil when the session ends in an orderly
// way and an error when the viewer is lost.
func (s *session) run() error {
	defer s.timer.Stop()
	fallback := time.NewTicker(s.fallback)
	defer fallback.Stop()
	silent := time.NewTicker(max(s.silence/5, time.Millisecond))
	defer silent.Stop()

	s.trigger()
	for {
		var err error
		select {
		case <-s.ctx.Done():
			return nil
		case rerr := <-s.readErr:
			// A viewer that closes its end while a frame it has not read is
			// on its way resets the connection. It has left all the same.
			if s.ctx.Err() != nil || errors.Is(rerr, io.EOF) || errors.Is(rerr, syscall.ECONNRESET) {
				return nil
			}
			return fmt.Errorf("attach: read: %w", rerr)
		case <-s.ctl.Done():
			err = s.controlGone()
		case <-s.outputCh:
			s.trigger()
		case sig := <-s.signals:
			err = s.forwardSignal(sig)
		case ev := <-s.ctl.Events():
			if ev.Name == "layout-change" || ev.Name == "window-close" || ev.Name == "session-window-changed" {
				s.trigger()
			}
		case <-s.inWake:
			err = s.deliverInput()
		case <-s.sizeWake:
			err = s.applySize()
		case <-s.ackWake:
			s.absorbAck()
			if s.blockedAck && s.want {
				s.blockedAck = false
				s.schedule(time.Now().Add(s.settle), true)
			}
			if s.histWait && s.sb.carrier == 0 {
				s.histWait = false
				s.trigger()
			}
		case <-fallback.C:
			s.trigger()
		case <-silent.C:
			if idle := time.Since(s.started) - time.Duration(s.lastRecv.Load()); idle > s.silence {
				return fmt.Errorf("attach: nothing received from the viewer for %v", idle.Round(time.Second))
			}
		case <-s.timerC:
			s.timerC = nil
			if s.histDue {
				s.histDue = false
				s.want = true
			}
			err = s.attempt()
		}
		if err == nil {
			continue
		}
		if err = s.classify(err); err != nil {
			var end *endSession
			if errors.As(err, &end) {
				s.sendExit(end.text)
				return nil
			}
			return err
		}
	}
}

// classify turns tmux errors that mean the end of the session into
// endSession; errors it does not know are returned unchanged.
func (s *session) classify(err error) error {
	switch {
	case errors.Is(err, tmuxctl.ErrNoPane):
		return &endSession{"pane closed"}
	case errors.Is(err, tmuxctl.ErrClosed):
		if end := s.controlGone(); end != nil {
			return end
		}
	}
	return err
}

// forwardSignal passes a bell or a clipboard write of the program in the pane
// on to the viewer. A read-only viewer gets them too: what the program copies
// is the user's own data, and the viewer is where the user is.
func (s *session) forwardSignal(sig tmuxctl.Signal) error {
	ev := &wire.Event{Kind: wire.EventBell}
	if sig.Kind == tmuxctl.SignalClipboard {
		ev = &wire.Event{Kind: wire.EventClipboard, Data: sig.Data}
	}
	if err := s.conn.Write(ev); err != nil {
		return fmt.Errorf("attach: send %s: %w", ev.Kind, err)
	}
	return nil
}

func (s *session) sendExit(text string) {
	if err := s.conn.Write(&wire.Event{Kind: wire.EventExit, Text: text}); err != nil {
		s.log.Debug("exit event not delivered", "err", err)
	}
}

// controlGone works out why the control client is gone.
func (s *session) controlGone() error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), s.tmuxTO)
	defer cancel()
	if !s.o.Target.Running(ctx) {
		return &endSession{"tmux exited"}
	}
	if _, err := tmuxctl.SessionOf(ctx, s.o.Target, s.pane); errors.Is(err, tmuxctl.ErrNoPane) {
		return &endSession{"pane closed"}
	}
	return &endSession{"session closed"}
}

// reattachControl moves the session's control client to newSession after the
// pane moved across tmux sessions, so %output, bells and OSC 52 continue.
func (s *session) reattachControl(newSession string) bool {
	ctx, cancel := context.WithTimeout(s.ctx, 2*s.tmuxTO)
	defer cancel()
	ctl, err := tmuxctl.Attach(ctx, s.o.Target, newSession)
	if err != nil {
		s.log.Warn("reattach after pane session move failed", "from", s.sessionID, "to", newSession, "err", err)
		return false
	}
	old := s.ctl
	s.ctl = ctl
	s.sessionID = newSession
	s.outputCh = ctl.Output(s.pane)
	s.signals = ctl.Signals(s.pane)
	_ = old.Close()
	s.log.Info("reattached control client after pane moved session", "session", newSession)
	return true
}

func (s *session) tmuxCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(s.ctx, s.tmuxTO)
}

// trigger asks for a capture soon.
func (s *session) trigger() {
	now := time.Now()
	switch {
	case !s.want:
		s.want = true
		s.schedule(now.Add(s.settle), true)
	case s.deferred:
		// Output is the cue to look at the pane again.
		s.schedule(now.Add(s.settle), false)
	}
}

// schedule arms the attempt timer for at. Unless force is set it only ever
// brings an already scheduled attempt forward.
func (s *session) schedule(at time.Time, force bool) {
	if !force && s.timerC != nil && !at.Before(s.at) {
		return
	}
	s.at = at
	s.timer.Reset(max(time.Until(at), 0))
	s.timerC = s.timer.C
}

func (s *session) unschedule() {
	s.timer.Stop()
	s.timerC = nil
}

func (s *session) absorbAck() {
	acked, now := min(s.ackMax.Load(), s.nextID), time.Now()
	// The reference is read first: the frame being acknowledged must not be
	// measured against itself.
	ref := s.pacer.ref()
	s.pacer.onAck(acked, now)
	if s.sb != nil {
		s.sb.onAck(acked, now, ref)
	}
}

// attempt tries to capture and send the pane's current state. When sending is
// not allowed yet nothing is captured and nothing is queued: the next attempt
// captures whatever the pane shows by then.
func (s *session) attempt() error {
	if !s.want {
		return nil
	}
	now := time.Now()
	s.absorbAck()
	if ok, wait := s.pacer.ready(now); !ok {
		if wait > 0 {
			s.schedule(now.Add(wait), true)
		} else {
			s.blockedAck = true
		}
		return nil
	}
	s.blockedAck = false
	// Output seen so far is covered by the capture about to be taken.
	select {
	case <-s.outputCh:
	default:
	}
	seq := s.delivered

	probe := -1
	if s.sb != nil {
		probe = s.sb.probe()
	}
	ctx, cancel := s.tmuxCtx()
	snap, err := s.ctl.CaptureProbe(ctx, s.pane, probe)
	cancel()
	if err != nil {
		if s.ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, tmuxctl.ErrNoPane) || errors.Is(err, tmuxctl.ErrClosed) {
			return err
		}
		s.failures++
		s.log.Warn("capture failed", "err", err, "failures", s.failures)
		if s.failures >= maxCaptureFailures {
			return fmt.Errorf("attach: capturing %s keeps failing: %w", s.pane, err)
		}
		s.schedule(now.Add(failureBackoff), true)
		return nil
	}
	s.failures = 0
	if snap.Dead {
		return &endSession{"pane closed"}
	}
	if snap.SessionID != "" && snap.SessionID != s.sessionID {
		s.reattachControl(snap.SessionID)
	}
	if snap.Sync {
		if s.syncSince.IsZero() {
			s.syncSince = now
		}
		if now.Sub(s.syncSince) < s.syncMax {
			s.deferred = true
			s.schedule(now.Add(s.syncRetry), true)
			return nil
		}
	}
	s.deferred = false
	s.syncSince = time.Time{}
	s.want = false
	s.unschedule()

	cur := &frame.State{
		Cols: snap.Cols, Rows: snap.Rows, Lines: snap.Lines,
		Cursor: snap.Cursor, Modes: snap.Modes, Title: snap.Title,
	}
	f, changed := frame.Diff(s.last, cur)
	// A frame that carries nothing, sent to learn the link's round trip.
	bare := !changed && s.wantReference(snap, now)
	var hist historyBatch
	if !bare {
		if hist, err = s.history(snap, now); err != nil {
			return err
		}
	}
	if changed || !hist.empty() || bare {
		s.nextID++
		f.ID = s.nextID
		f.InputSeq = seq
		f.History, f.HistoryReset = hist.lines, hist.reset
		s.sentMax.Store(f.ID)
		before := s.conn.Written()
		if err := s.conn.Write(&f); err != nil {
			return fmt.Errorf("attach: send frame: %w", err)
		}
		sent, wire := time.Now(), int(s.conn.Written()-before)
		s.pacer.onSend(f.ID, sent, wire)
		if len(hist.lines) > 0 {
			s.sb.sent(f.ID, sent, wire)
		}
		if bare {
			s.bareID = f.ID
		}
		s.last = cur
	}
	s.historyFollowUp(snap, now)
	return nil
}

// wantReference reports that an empty frame should go out before more
// history. History is sized by how much later than a frame of no size its
// frames are acknowledged. While the viewer types or the screen changes a
// little, such frames come by themselves; while only history crosses the
// link, none does, and frames of history measured against one another would
// all look free.
func (s *session) wantReference(snap *tmuxctl.Snapshot, now time.Time) bool {
	b := s.sb
	if b == nil || b.blocked(now) || !b.pending(snap) {
		return false
	}
	if s.bareID != 0 {
		if s.ackMax.Load() < s.bareID {
			return false
		}
		s.bareID = 0
	}
	return now.Sub(s.pacer.lightAt) > referenceRefresh
}

// history returns the scrollback rows to send with the frame made from snap.
// A failed read of the history is not fatal: the frame goes without, and the
// next one tries again.
func (s *session) history(snap *tmuxctl.Snapshot, now time.Time) (historyBatch, error) {
	if s.sb == nil {
		return historyBatch{}, nil
	}
	s.histWait = false
	ctx, cancel := s.tmuxCtx()
	defer cancel()
	// Frames that are far apart, on a link with a long round trip, may each
	// take more requests' worth of history: the tmux server's time spent on
	// history stays about the same share.
	requests := 1 + int(s.pacer.interval()/(2*minFrameInterval))
	b, err := s.sb.collect(ctx, s.ctl, s.pane, snap, now, s.typed, requests)
	if err != nil {
		if s.ctx.Err() != nil {
			return historyBatch{}, nil
		}
		if errors.Is(err, tmuxctl.ErrNoPane) || errors.Is(err, tmuxctl.ErrClosed) {
			return historyBatch{}, err
		}
		s.log.Warn("reading history failed", "err", err)
		// What the viewer holds is unknown now: start over.
		s.sb.invalidate(now)
		return historyBatch{}, nil
	}
	return b, nil
}

// historyFollowUp makes sure the frame loop runs again while the viewer lacks
// rows of the history snap describes, although the screen may not change.
func (s *session) historyFollowUp(snap *tmuxctl.Snapshot, now time.Time) {
	b := s.sb
	if b == nil || !b.pending(snap) {
		return
	}
	switch {
	case b.carrier != 0:
		// The acknowledgement of the frame that carries the last batch
		// triggers the next one.
		s.histWait = true
	case now.Before(b.holdUntil) || now.Before(b.yieldUntil):
		at := b.holdUntil
		if b.yieldUntil.After(at) {
			at = b.yieldUntil
		}
		s.histDue = true
		s.schedule(at, true)
	default:
		// The history changed while it was read: look again shortly.
		s.histDue = true
		s.schedule(now.Add(historyRetry), true)
	}
}

// deliverInput passes queued input to the pane, in order and in as few tmux
// calls as possible.
func (s *session) deliverInput() error {
	s.mu.Lock()
	n, size := 0, 0
	for n < len(s.inQueue) && (n == 0 || size+len(s.inQueue[n].Data) <= maxInputBatch) {
		size += len(s.inQueue[n].Data)
		n++
	}
	batch := make([]wire.Input, n)
	copy(batch, s.inQueue[:n])
	s.inQueue = s.inQueue[n:]
	s.inBytes -= size
	more := len(s.inQueue) > 0
	s.mu.Unlock()
	wake(s.inRoom)
	if more {
		wake(s.inWake)
	}
	if n == 0 {
		return nil
	}

	// Input is what takes the window back from the desk or from another
	// viewer, so the pin is settled before the keys go in.
	if s.hold != nil {
		s.pinned(s.hold.Input(s.ctx))
	}
	data := make([]byte, 0, size)
	for _, in := range batch {
		data = append(data, in.Data...)
	}
	ctx, cancel := s.tmuxCtx()
	err := s.ctl.SendBytes(ctx, s.pane, data)
	cancel()
	if err != nil {
		if s.ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, tmuxctl.ErrNoPane) || errors.Is(err, tmuxctl.ErrClosed) {
			return err
		}
		// Not retried: replaying keystrokes later would be worse than losing
		// them. The viewer sees the missing echo.
		s.log.Warn("sending input failed", "err", err, "bytes", len(data))
		return nil
	}
	s.delivered = batch[len(batch)-1].Seq
	s.typed = time.Now()
	s.trigger()
	return nil
}

// applySize follows the viewer's latest terminal size.
func (s *session) applySize() error {
	s.mu.Lock()
	cols, rows, fresh := s.wantCols, s.wantRows, s.sizeNew
	resized := s.resized
	s.sizeNew, s.resized = false, false
	s.mu.Unlock()
	if resized && s.sb != nil {
		// The viewer's terminal reflowed its scrollback, or moved rows
		// between scrollback and screen, in ways this side cannot follow:
		// send the history again.
		s.sb.invalidate(time.Now())
		s.trigger()
	}
	if !fresh || s.hold == nil {
		return nil
	}
	s.pinned(s.hold.Resize(s.ctx, cols, rows))
	return nil
}

// pinned reports the outcome of a pin. A failure is not fatal: the session
// goes on with the pane at whatever size it has, and the viewer is told once.
// Success asks for a frame at the new size.
func (s *session) pinned(err error) {
	if err != nil {
		s.notice("could not resize the remote pane: " + err.Error())
		return
	}
	s.trigger()
}

func (s *session) notice(text string) {
	if s.pinNoticed {
		return
	}
	s.pinNoticed = true
	if err := s.conn.Write(&wire.Event{Kind: wire.EventNotice, Text: text}); err != nil {
		s.log.Debug("notice not delivered", "err", err)
	}
}
