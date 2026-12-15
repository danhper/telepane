package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// yieldInterval is how often the desk's clients are looked at.
	yieldInterval = time.Second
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
)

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
	Owner  string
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
	ack := &wire.HelloAck{Host: o.Host, Version: o.Version, TmuxVersion: o.TmuxVersion}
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
	defer func() { _ = ctl.Close() }()

	if err := wire.Accept(conn, hello, ack); err != nil {
		return err
	}

	s := &session{
		ctx:       ctx,
		conn:      conn,
		ctl:       ctl,
		o:         o,
		log:       log.With("pane", p.Pane),
		pane:      p.Pane,
		sessionID: sessionID,
		readOnly:  p.ReadOnly,
		pacer:     newPacer(),
		stop:      make(chan struct{}),
		inWake:    make(chan struct{}, 1),
		sizeWake:  make(chan struct{}, 1),
		ackWake:   make(chan struct{}, 1),
		readErr:   make(chan error, 1),
		wantCols:  p.Cols,
		wantRows:  p.Rows,
		settle:    settleDelay,
		fallback:  fallbackInterval,
		syncRetry: syncRetry,
		syncMax:   syncMax,
		yieldEach: yieldInterval,
		silence:   silenceTimeout,
		tmuxTO:    tmuxTimeout,
	}
	s.timer = time.NewTimer(time.Hour)
	s.timer.Stop()
	s.outputCh = ctl.Output(p.Pane)
	s.lastRecv.Store(time.Now().UnixNano())
	s.touch()
	defer close(s.stop)
	// Unpin comes before the deferred ctl.Close and uses its own context: ctx
	// may be cancelled already, and the window must still be put back.
	defer s.release()

	go s.readLoop()
	if !s.readOnly {
		s.pinTo(p.Cols, p.Rows)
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
	o         AttachOptions
	log       *slog.Logger
	pane      string
	sessionID string
	readOnly  bool

	settle, fallback, syncRetry, syncMax, yieldEach, silence, tmuxTO time.Duration

	// Written by the reader goroutine.
	stop     chan struct{} // closed when ServeAttach returns
	mu       sync.Mutex
	inQueue  []wire.Input
	wantCols int
	wantRows int
	sizeNew  bool
	inWake   chan struct{}
	sizeWake chan struct{}
	ackWake  chan struct{}
	readErr  chan error
	ackMax   atomic.Uint64
	lastRecv atomic.Int64 // unix nanoseconds

	// Frame loop state.
	pacer      *pacer
	pin        *tmuxctl.Pin
	pinCols    int
	pinRows    int
	pinNoticed bool
	lastTouch  int64 // unix seconds of the viewer's last input or resize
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
		s.lastRecv.Store(time.Now().UnixNano())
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
			s.mu.Lock()
			s.inQueue = append(s.inQueue, *m)
			s.mu.Unlock()
			wake(s.inWake)
		case *wire.Resize:
			if s.readOnly || m.Cols < minAttachSize || m.Cols > maxAttachSize ||
				m.Rows < minAttachSize || m.Rows > maxAttachSize {
				continue
			}
			s.mu.Lock()
			s.wantCols, s.wantRows, s.sizeNew = m.Cols, m.Rows, true
			s.mu.Unlock()
			wake(s.sizeWake)
		case *wire.Ack:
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
	yield := time.NewTicker(s.yieldEach)
	defer yield.Stop()
	silent := time.NewTicker(max(s.silence/5, time.Millisecond))
	defer silent.Stop()

	s.trigger()
	for {
		var err error
		select {
		case <-s.ctx.Done():
			return nil
		case rerr := <-s.readErr:
			if s.ctx.Err() != nil || errors.Is(rerr, io.EOF) {
				return nil
			}
			return fmt.Errorf("attach: read: %w", rerr)
		case <-s.ctl.Done():
			err = s.controlGone()
		case <-s.outputCh:
			s.trigger()
		case ev := <-s.ctl.Events():
			if ev.Name == "layout-change" {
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
		case <-fallback.C:
			s.trigger()
		case <-yield.C:
			err = s.checkYield()
		case <-silent.C:
			if idle := time.Since(time.Unix(0, s.lastRecv.Load())); idle > s.silence {
				return fmt.Errorf("attach: nothing received from the viewer for %v", idle.Round(time.Second))
			}
		case <-s.timerC:
			s.timerC = nil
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

func (s *session) tmuxCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(s.ctx, s.tmuxTO)
}

// touch records that the viewer just did something.
func (s *session) touch() { s.lastTouch = time.Now().Unix() }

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
	s.pacer.onAck(s.ackMax.Load(), time.Now())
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

	ctx, cancel := s.tmuxCtx()
	snap, err := s.ctl.Capture(ctx, s.pane)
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
	if !changed {
		return nil
	}
	s.nextID++
	f.ID = s.nextID
	f.InputSeq = seq
	if err := s.conn.Write(&f); err != nil {
		return fmt.Errorf("attach: send frame: %w", err)
	}
	s.pacer.onSend(f.ID, time.Now())
	s.last = cur
	return nil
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
	more := len(s.inQueue) > 0
	s.mu.Unlock()
	if more {
		wake(s.inWake)
	}
	if n == 0 {
		return nil
	}

	s.touch()
	s.ensurePinned()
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
	s.trigger()
	return nil
}

// applySize follows the viewer's latest terminal size.
func (s *session) applySize() error {
	s.mu.Lock()
	cols, rows, fresh := s.wantCols, s.wantRows, s.sizeNew
	s.sizeNew = false
	s.mu.Unlock()
	if !fresh || s.readOnly {
		return nil
	}
	s.touch()
	if s.pin != nil && s.pinCols == cols && s.pinRows == rows {
		return nil
	}
	if s.pin == nil {
		s.pinTo(cols, rows)
	} else {
		ctx, cancel := s.tmuxCtx()
		err := s.ctl.Resize(ctx, s.pin, cols, rows)
		cancel()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, tmuxctl.ErrNoPane) || errors.Is(err, tmuxctl.ErrClosed) {
				return err
			}
			s.log.Warn("resizing the pane failed", "err", err)
			s.notice("could not resize the remote pane: " + err.Error())
		} else {
			s.pinCols, s.pinRows = cols, rows
		}
	}
	s.trigger()
	return nil
}

// ensurePinned pins the pane again after the session yielded to the desk.
func (s *session) ensurePinned() {
	if s.readOnly || s.pin != nil {
		return
	}
	s.mu.Lock()
	cols, rows := s.wantCols, s.wantRows
	s.mu.Unlock()
	s.pinTo(cols, rows)
}

// pinTo pins the pane to cols x rows. A failure is not fatal: the session
// goes on with the pane at whatever size it has, and the viewer is told once.
func (s *session) pinTo(cols, rows int) {
	ctx, cancel := s.tmuxCtx()
	pin, err := s.ctl.Pin(ctx, s.pane, cols, rows, s.o.Owner)
	cancel()
	if err != nil {
		s.log.Warn("pinning the pane failed", "err", err)
		s.notice("could not resize the remote pane: " + err.Error())
		return
	}
	s.pin, s.pinCols, s.pinRows = pin, cols, rows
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

// release puts the window back as it was. ctx may be cancelled by now, so it
// has its own.
func (s *session) release() {
	if s.pin == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.tmuxTO)
	defer cancel()
	if err := s.ctl.Unpin(ctx, s.pin); err != nil {
		s.log.Warn("releasing the pane failed", "err", err)
	}
	s.pin = nil
}

// checkYield releases the window when somebody types at a regular client of
// the session: the desk has priority over the viewer.
func (s *session) checkYield() error {
	if s.pin == nil {
		return nil
	}
	ctx, cancel := s.tmuxCtx()
	res, err := s.ctl.Run(ctx, "list-clients -t "+tmuxctl.Quote(s.sessionID)+
		" -F "+tmuxctl.Quote("#{client_control_mode} #{client_activity}"))
	cancel()
	if err != nil {
		if s.ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, tmuxctl.ErrClosed) {
			return err
		}
		s.log.Debug("listing clients failed", "err", err)
		return nil
	}
	if res[0].Err != nil {
		s.log.Debug("listing clients failed", "err", res[0].Err)
		return nil
	}
	for _, line := range res[0].Lines {
		mode, act, ok := strings.Cut(line, " ")
		if !ok || mode != "0" {
			continue
		}
		if at, err := strconv.ParseInt(act, 10, 64); err == nil && at > s.lastTouch {
			s.log.Debug("yielding to a client of the host")
			s.release()
			s.trigger()
			return nil
		}
	}
	return nil
}
