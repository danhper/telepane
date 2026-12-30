// Package viewer is the local side of an attach session: it connects to a
// daemon, paints the frames it receives and sends back what the user types.
package viewer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/wire"
)

// Timing and limits. They are variables so that tests can shorten them; set
// them before calling Run.
var (
	pingInterval     = 2 * time.Second
	silenceTimeout   = 6 * time.Second
	backoffMin       = 100 * time.Millisecond
	backoffMax       = 2 * time.Second
	dialErrDelay     = 2 * time.Second
	inputMaxAge      = 5 * time.Second
	inputMaxBytes    = 4 << 10
	noticeTTL        = 4 * time.Second
	handshakeTimeout = 10 * time.Second
	writeTimeout     = 5 * time.Second
	dialTimeout      = 5 * time.Second
	outQueueLen      = 256
)

// minAttachSize matches the daemon's minimum accepted attach/resize dimension,
// so a transiently tiny terminal split is clamped instead of rejected.
const minAttachSize = 2

// Options configures Run.
type Options struct {
	Addr     string // daemon address host:port
	Pane     string // tmux pane id on the remote host, e.g. "%12"
	Label    string // what to call the remote in notices, e.g. "duvel"
	ReadOnly bool
	// Scrollback is the most lines of the remote pane's history to keep in
	// the terminal's scrollback. With zero the viewer stays on the alternate
	// screen and the terminal's scrollback is left alone.
	Scrollback int
	// ClearSaves reports that the terminal moves the rows in use to its
	// scrollback when the screen is erased, as tmux does.
	ClearSaves bool
	Host       string // this machine's name, for Hello
	Version    string
	Term       Terminal
	// Dial connects to addr. The default is TCP with a 5 s timeout.
	Dial func(ctx context.Context, addr string) (net.Conn, error)
	// Logger receives diagnostics. nil discards them. Input and screen content
	// are never logged.
	Logger *slog.Logger

	// Copy receives what a program in the remote pane copies (OSC 52). nil
	// drops it, unless CopyOSC52 is set.
	Copy TextSink
	// CopyOSC52 also hands what the remote program copies to the terminal,
	// as an OSC 52, for terminals that set the clipboard from it.
	CopyOSC52 bool
	// Images, PutImage and PasteKeys make image paste work: when the user
	// types one of PasteKeys and the local clipboard holds an image, it is
	// uploaded with PutImage before the key is sent. Image paste is off when
	// any of them is missing.
	Images    ImageSource
	PutImage  PutImageFunc
	PasteKeys [][]byte
	// Predict controls speculative local echo of typed keys.
	Predict PredictMode
}

// Run shows the pane until it ends. It returns a short message for the user
// and a nil error for a normal end, or an error for a fatal condition such as
// a refusal by the daemon or trouble with the terminal.
func Run(ctx context.Context, o Options) (message string, err error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Dial == nil {
		o.Dial = defaultDial
	}
	cols, rows, err := o.Term.Size()
	if err != nil {
		return "", fmt.Errorf("terminal size: %w", err)
	}
	restore, err := o.Term.MakeRaw()
	if err != nil {
		return "", fmt.Errorf("terminal raw mode: %w", err)
	}
	p := frame.NewPainter(o.Term, cols, rows)
	p.ClearSaves(o.ClearSaves)
	p.SetMirrorModes(!o.ReadOnly)
	// One deferred function so the order holds on every path, panics included:
	// the painter leaves the alternate screen before the mode is restored.
	defer func() {
		_ = p.Stop()
		if rerr := restore(); rerr != nil && err == nil {
			err = fmt.Errorf("restore terminal: %w", rerr)
		}
	}()
	if err := p.Start(); err != nil {
		return "", fmt.Errorf("terminal: %w", err)
	}
	v := &viewer{o: o, log: o.Logger, p: p, cols: cols, rows: rows, predict: newPredictor(o.Predict)}
	return v.run(ctx)
}

func defaultDial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

type pendingInput struct {
	at   time.Time
	data []byte
}

// outMsg is a message queued for the daemon. at is when the user typed an
// Input, so that its age survives a requeue.
type outMsg struct {
	m  wire.Message
	at time.Time
}

type dialResult struct {
	conn     net.Conn
	wc       *wire.Conn
	err      error
	rejected bool
	cols     int
	rows     int
	// scrollback reports that the daemon sends the pane's history.
	scrollback bool
}

// session is one established connection.
type session struct {
	conn net.Conn
	wc   *wire.Conn
	msgs chan wire.Message
	dead chan error
	out  chan outMsg
	stop chan struct{}
	// writerDone is closed when writeLoop has returned; failed is then the
	// message whose write did not complete, if any.
	writerDone chan struct{}
	failed     *outMsg

	seq       uint64
	gotFrame  bool
	silence   *time.Timer
	helloCols int
	helloRows int
	lag       lagState
	// scrollback reports that the daemon sends the pane's history on this
	// connection. The viewer then shows a pane that is on its main screen on
	// the terminal's main screen, whose scrollback receives that history.
	scrollback bool
}

type viewer struct {
	o   Options
	log *slog.Logger
	p   *frame.Painter

	cols, rows int
	state      *frame.State // per connection; nil until its first frame
	shown      *frame.State // what is on screen, for repaints

	sess      *session
	dialing   bool
	dialCh    chan dialResult
	dialSince time.Time
	retry     *time.Timer
	backoff   time.Duration

	connNotice   string
	lagNotice    string
	lagTimer     *time.Timer
	evNotice     string
	evTimer      *time.Timer
	predict      predictor
	predictTimer *time.Timer
	predictDirty bool

	escState   detachEscState
	escBracket bracketTracker

	pending      []pendingInput
	pendingBytes int
	overflow     bool

	copier *copier
	// Image paste: the paste in progress, the last image uploaded, and
	// whether the user's input is inside a bracketed paste.
	paste        pasteState
	pasteGen     uint64
	pasteCh      chan pasteResult
	pasteTimer   *time.Timer
	sent         *sentImage
	pasteBracket bracketTracker

	// owned reports that the terminal's scrollback may hold rows of the
	// remote pane: a frame was drawn with scrollback on. From then on the
	// terminal can have moved rows of the pane there by itself, when it was
	// resized, besides the history rows the viewer put there. Until then a
	// reset has nothing of the viewer's to drop, and what the terminal held
	// before the viewer started is kept.
	owned bool

	runCtx context.Context
	wg     sync.WaitGroup
}

var errTerminalClosed = errors.New("terminal closed")

func (v *viewer) run(ctx context.Context) (string, error) {
	var cancel context.CancelFunc
	v.runCtx, cancel = context.WithCancel(ctx)
	done := make(chan struct{})
	v.dialCh = make(chan dialResult, 1)
	v.backoff = backoffMin
	v.retry = time.NewTimer(time.Hour)
	v.retry.Stop()
	v.evTimer = time.NewTimer(time.Hour)
	v.evTimer.Stop()
	v.lagTimer = time.NewTimer(time.Hour)
	v.lagTimer.Stop()
	v.predictTimer = time.NewTimer(time.Hour)
	v.predictTimer.Stop()
	v.pasteTimer = time.NewTimer(time.Hour)
	v.pasteTimer.Stop()
	v.pasteCh = make(chan pasteResult, 1)
	defer func() {
		close(done)
		cancel()
		v.drop("ending")
		v.wg.Wait()
		select {
		case r := <-v.dialCh:
			if r.wc != nil {
				r.wc.Close()
			}
			if r.conn != nil {
				_ = r.conn.Close()
			}
		default:
		}
		v.retry.Stop()
		v.evTimer.Stop()
		v.lagTimer.Stop()
		v.predictTimer.Stop()
		v.pasteTimer.Stop()
	}()

	inputCh := make(chan []byte)
	inputErr := make(chan error, 1)
	go v.readInput(done, inputCh, inputErr)

	if v.o.Copy != nil {
		v.copier = newCopier(v.o.Copy)
		v.wg.Add(1)
		go func() {
			defer v.wg.Done()
			v.copier.run(v.runCtx, done, func(err error) {
				v.log.Debug("setting the clipboard failed", "err", err)
			})
		}()
	}

	pings := time.NewTicker(pingInterval)
	defer pings.Stop()
	resized := v.o.Term.Resized()

	v.connNotice = "connecting to " + v.o.Label + "..."
	if err := v.refreshNotice(); err != nil {
		return "", err
	}
	v.startDial()

	for {
		var (
			msgs    <-chan wire.Message
			dead    <-chan error
			silence <-chan time.Time
		)
		if s := v.sess; s != nil {
			msgs, dead, silence = s.msgs, s.dead, s.silence.C
		}
		var err error
		select {
		case <-ctx.Done():
			return "detached", nil
		case chunk := <-inputCh:
			if v.onInput(chunk) {
				return "detached", nil
			}
			err = v.flushPredictPaint()
		case rerr := <-inputErr:
			v.log.Debug("terminal read ended", "err", rerr)
			return errTerminalClosed.Error(), nil
		case <-resized:
			err = v.onResize()
		case r := <-v.dialCh:
			var reject error
			reject, err = v.onDialed(r)
			if reject != nil {
				return "", reject
			}
		case <-v.retry.C:
			v.startDial()
		case m := <-msgs:
			var end bool
			var msg string
			msg, end, err = v.onMessage(m)
			if end {
				return msg, nil
			}
		case e := <-dead:
			v.log.Debug("connection lost", "err", e)
			v.drop(e.Error())
		case <-silence:
			v.log.Debug("daemon silent, reconnecting")
			v.drop("silence")
		case <-pings.C:
			if v.sess != nil {
				v.sendPing(time.Now())
			}
		case <-v.lagTimer.C:
			err = v.updateLag(time.Now())
		case <-v.predictTimer.C:
			now := time.Now()
			changed := v.predict.onTick(now)
			v.armPredictTimer(now)
			if changed && v.state != nil {
				if perr := v.p.Paint(v.predict.Apply(v.state, now)); perr != nil {
					err = fmt.Errorf("terminal: %w", perr)
				}
			}
		case <-v.evTimer.C:
			v.evNotice = ""
			err = v.refreshNotice()
		case r := <-v.pasteCh:
			err = v.onPasteResult(r)
		case <-v.pasteTimer.C:
			err = v.onPasteTimeout()
		}
		if err != nil {
			return "", err
		}
	}
}

// readInput hands what the user types to the loop. It is the one goroutine
// that can outlive Run, because Term.Read cannot be interrupted; done makes
// sure it can then no longer affect anything.
func (v *viewer) readInput(done <-chan struct{}, out chan<- []byte, errc chan<- error) {
	buf := make([]byte, 4096)
	for {
		n, err := v.o.Term.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			select {
			case out <- chunk:
			case <-done:
				return
			}
		}
		if err != nil {
			select {
			case errc <- err:
			case <-done:
			}
			return
		}
	}
}

func (v *viewer) startDial() {
	v.dialing = true
	if v.dialSince.IsZero() {
		v.dialSince = time.Now()
	}
	cols, rows := clampSize(v.cols, v.rows)
	v.wg.Add(1)
	go func() {
		defer v.wg.Done()
		v.dialCh <- v.dial(cols, rows)
	}()
}

func clampSize(cols, rows int) (int, int) {
	return max(cols, minAttachSize), max(rows, minAttachSize)
}

func (v *viewer) dial(cols, rows int) dialResult {
	res := dialResult{cols: cols, rows: rows}
	conn, err := v.o.Dial(v.runCtx, v.o.Addr)
	if err != nil {
		res.err = err
		return res
	}
	// Closing the connection is the only way to interrupt a handshake.
	stop := context.AfterFunc(v.runCtx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	wc := wire.NewConn(conn)
	hello := &wire.Hello{
		Kind:    wire.KindAttach,
		Host:    v.o.Host,
		Version: v.o.Version,
		Attach: &wire.AttachParams{
			Pane: v.o.Pane, Cols: cols, Rows: rows, ReadOnly: v.o.ReadOnly,
			Scrollback: v.o.Scrollback,
		},
	}
	ack, err := wire.ClientHandshake(wc, hello)
	if err != nil {
		res.err = err
		if errors.Is(err, wire.ErrRejected) {
			res.rejected = true
			if ack != nil && ack.Error != "" {
				res.err = errors.New(ack.Error)
			} else {
				res.err = errors.New("refused by the daemon")
			}
		}
		wc.Close()
		_ = conn.Close()
		return res
	}
	_ = conn.SetDeadline(time.Time{})
	// Bound every later write: a daemon that stops reading must not stall the
	// write loop for ever.
	wc.SetWriteTimeout(writeTimeout)
	res.conn, res.wc = conn, wc
	res.scrollback = ack.Scrollback && v.o.Scrollback > 0
	return res
}

// onDialed installs a new connection or schedules the next attempt. A non-nil
// reject ends the viewer.
func (v *viewer) onDialed(r dialResult) (reject, err error) {
	v.dialing = false
	if r.rejected {
		return r.err, nil
	}
	if r.err != nil {
		v.log.Debug("connect failed", "err", r.err)
		if !v.dialSince.IsZero() && time.Since(v.dialSince) >= dialErrDelay {
			prefix := "reconnecting to "
			suffix := ""
			if v.shown == nil {
				prefix = "connecting to "
				suffix = " (Ctrl-C to quit)"
			}
			v.connNotice = prefix + v.o.Label + ": " + shortDialError(r.err) + suffix
			if err := v.refreshNotice(); err != nil {
				return nil, err
			}
		}
		v.scheduleRetry()
		return nil, nil
	}
	v.dialSince = time.Time{}
	v.backoff = backoffMin
	s := &session{
		conn: r.conn, wc: r.wc,
		msgs:       make(chan wire.Message),
		dead:       make(chan error, 2),
		out:        make(chan outMsg, outQueueLen),
		stop:       make(chan struct{}),
		writerDone: make(chan struct{}),
		silence:    time.NewTimer(silenceTimeout),
		helloCols:  r.cols, helloRows: r.rows,
		scrollback: r.scrollback,
	}
	v.sess = s
	v.state = nil
	var swg sync.WaitGroup
	swg.Add(2)
	v.wg.Add(2)
	go func() { defer v.wg.Done(); defer swg.Done(); s.readLoop() }()
	go func() { defer v.wg.Done(); defer swg.Done(); defer close(s.writerDone); s.writeLoop() }()
	v.wg.Add(1)
	go func() {
		defer v.wg.Done()
		swg.Wait()
		s.wc.Close()
	}()
	cols, rows := clampSize(v.cols, v.rows)
	if r.cols != cols || r.rows != rows {
		v.send(&wire.Resize{Cols: cols, Rows: rows})
	}
	v.flushPending()
	return nil, nil
}

func (s *session) readLoop() {
	for {
		m, err := s.wc.Read()
		if err != nil {
			s.fail(err)
			return
		}
		select {
		case s.msgs <- m:
		case <-s.stop:
			return
		}
	}
}

func (s *session) writeLoop() {
	for {
		select {
		case m := <-s.out:
			if err := s.wc.Write(m.m); err != nil {
				s.failed = &m
				s.fail(err)
				return
			}
		case <-s.stop:
			return
		}
	}
}

func (s *session) fail(err error) {
	select {
	case s.dead <- err:
	default:
	}
}

func (v *viewer) scheduleRetry() {
	v.retry.Reset(v.backoff)
	v.backoff = min(v.backoff*2, backoffMax)
}

// drop closes the current connection, if any, and schedules a reconnect.
func (v *viewer) drop(why string) {
	s := v.sess
	if s == nil {
		return
	}
	v.log.Debug("dropping connection", "why", why)
	v.sess = nil
	v.state = nil
	v.sent = nil
	if v.lagTimer != nil {
		v.lagTimer.Stop()
	}
	v.lagNotice = ""
	if v.predictTimer != nil {
		v.predictTimer.Stop()
	}
	v.predict.reset()
	v.predictDirty = false
	v.escBracket.reset()
	v.pasteBracket.reset()
	close(s.stop)
	// Closing the connection ends a write in progress at once.
	_ = s.conn.Close()
	<-s.writerDone
	s.silence.Stop()
	v.pending = append(s.unsentInput(), v.pending...)
	v.limitPending()
	if v.runCtx.Err() != nil {
		return
	}
	// Release remote mouse/input modes while disconnected so local selection
	// and scrolling still work on the frozen screen.
	_ = v.p.ResetInputModes()
	v.dialSince = time.Now()
	v.connNotice = "reconnecting to " + v.o.Label + "..."
	_ = v.refreshNotice() // a failing terminal shows on the next paint
	v.scheduleRetry()
}

// unsentInput returns the Inputs that never reached the daemon, oldest first:
// the one whose write failed, then those still queued. The write loop has
// ended.
func (s *session) unsentInput() []pendingInput {
	var out []pendingInput
	add := func(m outMsg) {
		if in, ok := m.m.(*wire.Input); ok {
			out = append(out, pendingInput{at: m.at, data: in.Data})
		}
	}
	if s.failed != nil {
		add(*s.failed)
	}
	for {
		select {
		case m := <-s.out:
			add(m)
		default:
			return out
		}
	}
}

// limitPending enforces the size limit on pending, keeping the oldest input
// and dropping what does not fit: a hole in the middle would reorder what the
// user meant.
func (v *viewer) limitPending() {
	total := 0
	for i, p := range v.pending {
		if total+len(p.data) > inputMaxBytes {
			v.log.Debug("input dropped while disconnected", "bytes", len(p.data))
			v.pending = v.pending[:i]
			v.overflow = true
			break
		}
		total += len(p.data)
	}
	v.pendingBytes = total
}

// send queues m for the daemon. A full queue means the daemon is not reading,
// so the connection goes and send reports false.
func (v *viewer) send(m wire.Message) bool { return v.sendAt(m, time.Time{}) }

func (v *viewer) sendAt(m wire.Message, at time.Time) bool {
	s := v.sess
	if s == nil {
		return false
	}
	select {
	case s.out <- outMsg{m: m, at: at}:
		return true
	default:
		v.drop("write queue full")
		return false
	}
}

// sendInput queues p, as typed at p.at, for the daemon.
func (v *viewer) sendInput(p pendingInput) bool {
	s := v.sess
	if s == nil {
		return false
	}
	s.seq++
	seq := s.seq
	if !v.sendAt(&wire.Input{Seq: seq, Data: p.data}, p.at) {
		return false
	}
	now := time.Now()
	s.lag.noteInput(seq, now)
	if s.gotFrame {
		v.armLagTimer(now)
		if v.escBracket.in || v.pasteBracket.in {
			if v.predict.shouldShow(now) {
				v.predictDirty = true
			}
			v.predict.killEpoch()
		} else if v.predict.onInput(seq, p.data, v.state, now) {
			v.predictDirty = true
		}
		v.armPredictTimer(now)
	}
	return true
}

type detachEscState int

const (
	escLineStart detachEscState = iota
	escNone
	escTilde
)

// onInput handles what the user typed and reports whether the user asked to
// detach locally. In read-only mode, 'q' and Ctrl-C detach and all other bytes
// are dropped. While waiting for the first frame, Ctrl-C detaches. Otherwise,
// an SSH-style "~." after a newline (or at the start of input, outside
// bracketed paste) detaches, and "~~" sends a literal "~".
func (v *viewer) onInput(chunk []byte) bool {
	if v.o.ReadOnly {
		return bytes.ContainsAny(chunk, "q\x03")
	}
	if v.shown == nil && bytes.IndexByte(chunk, 0x03) >= 0 {
		return true
	}
	if v.paste.active {
		v.paste.held = append(v.paste.held, chunk...)
		return false
	}
	var detach bool
	chunk, detach = v.filterDetach(chunk)
	if detach {
		return true
	}
	if len(chunk) == 0 {
		return false
	}
	if i, n := v.findPasteKey(chunk); i >= 0 {
		if i > 0 {
			v.queueInput(chunk[:i])
		}
		v.startPaste(chunk[i:], n)
		return false
	}
	v.queueInput(chunk)
	return false
}

// filterDetach scans chunk for the local "~." detach sequence at line starts
// outside bracketed pastes.
func (v *viewer) filterDetach(chunk []byte) ([]byte, bool) {
	if v.escState == escNone && !v.escBracket.in && v.escBracket.n == 0 && !bytes.ContainsAny(chunk, "\r\n\x1b") {
		return chunk, false
	}
	out := make([]byte, 0, len(chunk)+1)
	for i := 0; i < len(chunk); i++ {
		c := chunk[i]
		wasIn := v.escBracket.in
		v.escBracket.step(c)
		if v.escBracket.in {
			if !wasIn && v.escState == escTilde {
				out = append(out, '~')
				v.escState = escNone
			}
			out = append(out, c)
			continue
		}
		if wasIn {
			// Closing byte of pasteEnd (\x1b[201~).
			out = append(out, c)
			v.escState = escNone
			continue
		}
		switch v.escState {
		case escLineStart:
			if c == '~' {
				v.escState = escTilde
			} else {
				out = append(out, c)
				if c != '\r' && c != '\n' {
					v.escState = escNone
				}
			}
		case escTilde:
			switch c {
			case '.':
				v.escState = escNone
				return nil, true
			case '~':
				out = append(out, '~')
				v.escState = escNone
			default:
				out = append(out, '~', c)
				if c == '\r' || c == '\n' {
					v.escState = escLineStart
				} else {
					v.escState = escNone
				}
			}
		case escNone:
			out = append(out, c)
			if c == '\r' || c == '\n' {
				v.escState = escLineStart
			}
		}
	}
	return out, false
}

// shortDialError extracts a concise human-readable reason from a dial error
// for the top-right status notice.
func shortDialError(err error) string {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		err = opErr.Err
	}
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) && sysErr.Err != nil {
		err = sysErr.Err
	}
	msg := err.Error()
	if len(msg) > 48 {
		msg = msg[:48]
	}
	return msg
}

// queueInput sends chunk to the daemon, or keeps it while disconnected.
func (v *viewer) queueInput(chunk []byte) {
	if off := v.p.CropOffset(); off > 0 && v.state != nil && hasMouseMode(v.state.Modes.Private) {
		chunk = adjustMouseY(chunk, off, v.state.Rows)
	}
	p := pendingInput{at: time.Now(), data: chunk}
	if v.sess != nil && v.sendInput(p) {
		return
	}
	// Disconnected: keep recent, small amounts only, so that old keystrokes do
	// not run long after they were typed. A failed send has dropped the
	// connection and put what it never delivered into pending, ahead of p.
	if v.overflow || v.pendingBytes+len(chunk) > inputMaxBytes {
		v.overflow = true
		v.log.Debug("input dropped while disconnected", "bytes", len(chunk))
		return
	}
	v.pending = append(v.pending, p)
	v.pendingBytes += len(chunk)
	v.log.Debug("input queued while disconnected", "bytes", len(chunk))
}

// flushPending sends the input typed while disconnected, in order. Whatever
// could not be queued, because the new connection failed again, goes back to
// pending after what that connection never delivered.
func (v *viewer) flushPending() {
	now := time.Now()
	todo := v.pending
	v.pending, v.pendingBytes, v.overflow = nil, 0, false
	for i, p := range todo {
		if now.Sub(p.at) > inputMaxAge {
			v.log.Debug("old input dropped", "bytes", len(p.data))
			continue
		}
		if !v.sendInput(p) {
			v.pending = append(v.pending, todo[i:]...)
			v.limitPending()
			return
		}
	}
}

func (v *viewer) onResize() error {
	cols, rows, err := v.o.Term.Size()
	if err != nil {
		v.log.Debug("terminal size", "err", err)
		return nil
	}
	if cols == v.cols && rows == v.rows {
		return nil
	}
	v.cols, v.rows = cols, rows
	v.p.Resize(cols, rows)
	v.predict.reset()
	if v.predictTimer != nil {
		v.predictTimer.Stop()
	}
	v.predictDirty = false
	var perr error
	if v.shown != nil {
		perr = v.p.Paint(v.shown)
	} else {
		perr = v.refreshNotice()
	}
	if perr != nil {
		return fmt.Errorf("terminal: %w", perr)
	}
	c, r := clampSize(cols, rows)
	v.send(&wire.Resize{Cols: c, Rows: r})
	return nil
}

// refreshNotice shows the connection notice, else the lag notice, else the
// daemon's notice, else nothing.
func (v *viewer) refreshNotice() error {
	text := v.connNotice
	if text == "" {
		text = v.lagNotice
	}
	if text == "" {
		text = v.evNotice
	}
	if err := v.p.Notice(text); err != nil {
		return fmt.Errorf("terminal: %w", err)
	}
	return nil
}

// onMessage handles a message from the daemon. end reports that the viewer is
// done, with msg for the user.
func (v *viewer) onMessage(m wire.Message) (msg string, end bool, err error) {
	s := v.sess
	s.silence.Reset(silenceTimeout)
	switch m := m.(type) {
	case *wire.Frame:
		next, aerr := frame.Apply(v.state, m)
		if aerr != nil {
			v.log.Debug("frame does not apply", "err", aerr)
			v.drop("bad frame")
			return "", false, nil
		}
		v.state, v.shown = next, next
		if !slices.Contains(next.Modes.Private, 2004) {
			v.escBracket.reset()
			v.pasteBracket.reset()
		}
		// Without scrollback everything is drawn on the alternate screen. With
		// it the terminal follows the pane, so that a program on the pane's
		// main screen is shown on the terminal's, above which the scrollback
		// is.
		v.p.SetAlt(!s.scrollback || next.Modes.Alt)
		if s.scrollback && (len(m.History) > 0 || m.HistoryReset) {
			v.p.Scrollback(m.History, m.HistoryReset && v.owned)
		}
		v.owned = v.owned || s.scrollback
		now := time.Now()
		v.predict.onFrame(next, m.InputSeq, m.Full, now)
		v.armPredictTimer(now)
		if perr := v.p.Paint(v.predict.Apply(next, now)); perr != nil {
			return "", false, fmt.Errorf("terminal: %w", perr)
		}
		if m.InputSeq > 0 {
			s.lag.confirmInput(m.InputSeq)
		}
		if !s.gotFrame {
			s.gotFrame = true
			v.connNotice = ""
			if err := v.refreshNotice(); err != nil {
				return "", false, err
			}
		}
		if err := v.updateLag(now); err != nil {
			return "", false, err
		}
		v.send(&wire.Ack{Frame: m.ID})
	case *wire.Pong:
		now := time.Now()
		v.log.Debug("round trip", "rtt", time.Duration(now.UnixNano()-m.T))
		confirmedSeq := s.lag.confirmPing(m.T)
		v.predict.onPong(confirmedSeq, now)
		v.armPredictTimer(now)
		if err := v.updateLag(now); err != nil {
			return "", false, err
		}
	case *wire.Event:
		switch m.Kind {
		case wire.EventExit:
			if m.Text == "" {
				return "pane closed", true, nil
			}
			return m.Text, true, nil
		case wire.EventNotice:
			return "", false, v.notice(m.Text)
		case wire.EventBell:
			if _, werr := v.o.Term.Write([]byte{7}); werr != nil {
				return "", false, fmt.Errorf("terminal: %w", werr)
			}
		case wire.EventClipboard:
			// A remote copy replaces what was on the remote clipboard, so do
			// not assume a previously uploaded image is still there.
			v.sent = nil
			if v.copier != nil {
				v.copier.put(m.Data)
			}
			if v.o.CopyOSC52 {
				if _, werr := v.o.Term.Write(osc52(m.Data)); werr != nil {
					return "", false, fmt.Errorf("terminal: %w", werr)
				}
			}
		}
	}
	return "", false, nil
}
