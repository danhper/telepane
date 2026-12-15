package tmuxctl

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrClosed is returned by Run when the control client has exited or was closed.
var ErrClosed = errors.New("tmuxctl: control client closed")

// ErrSkipped is the Result error of a command that tmux did not run because an
// earlier command in the same request failed.
var ErrSkipped = errors.New("tmuxctl: command skipped after an earlier error")

const (
	// readBuffer is large because %output lines for a busy pane are long.
	readBuffer = 1 << 20
	// maxBlockLine bounds one line kept from a reply block.
	maxBlockLine = 4 << 20
	// maxNotifyLine bounds one notification line; only its head is of interest.
	maxNotifyLine = 1 << 10
	eventBuffer   = 256
	closeGrace    = 2 * time.Second
)

// Event is a tmux notification other than %output, for example
// "layout-change" or "window-close". Name has no leading '%'.
type Event struct {
	Name string
	Args []string
}

// Result is the outcome of one command of a Run request.
type Result struct {
	Lines []string
	// Err is set when tmux answered %error; its text is the reply body.
	Err error
}

type reply struct {
	results []Result
	err     error
}

type request struct {
	n      int
	attach bool
	blocks []Result
	done   chan reply // capacity 1: the reader never blocks on it
}

// Control is a tmux control-mode client.
type Control struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser

	sendMu sync.Mutex // orders writes and the pending queue together

	mu      sync.Mutex
	pending []*request
	closed  bool
	outputs map[string]chan struct{}
	heights map[string]int

	events  chan Event
	done    chan struct{}
	err     error // set before done is closed
	closing atomic.Bool
	once    sync.Once
	stderr  *limitedBuffer
}

// Attach starts `tmux -C attach-session -t session -f ignore-size` against t
// and waits for the attach to succeed. The client ignores size so that it never
// influences window sizes.
func Attach(ctx context.Context, t Target, session string) (*Control, error) {
	// The process must outlive ctx, which only bounds the attach itself.
	cmd := t.Command(context.Background(), "-C", "attach-session", "-t", session, "-f", "ignore-size")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c := &Control{
		cmd:     cmd,
		stdin:   stdin,
		outputs: make(map[string]chan struct{}),
		heights: make(map[string]int),
		events:  make(chan Event, eventBuffer),
		done:    make(chan struct{}),
		stderr:  &limitedBuffer{max: 4096},
	}
	cmd.Stderr = c.stderr
	first := &request{n: 1, attach: true, done: make(chan reply, 1)}
	c.pending = append(c.pending, first)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tmuxctl: start tmux: %w", err)
	}
	go c.supervise(stdout)

	select {
	case r := <-first.done:
		if r.err == nil && r.results[0].Err != nil {
			r.err = r.results[0].Err
		}
		if r.err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("tmuxctl: attach to %q: %w", session, r.err)
		}
		return c, nil
	case <-ctx.Done():
		_ = c.Close()
		return nil, ctx.Err()
	}
}

// supervise owns stdout until EOF, then reaps the process.
func (c *Control) supervise(stdout io.Reader) {
	c.readLoop(stdout)
	werr := c.cmd.Wait()

	c.mu.Lock()
	c.closed = true
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()

	if !c.closing.Load() {
		msg := strings.TrimSpace(c.stderr.String())
		switch {
		case werr != nil && msg != "":
			c.err = fmt.Errorf("tmuxctl: control client exited: %w (%s)", werr, msg)
		case werr != nil:
			c.err = fmt.Errorf("tmuxctl: control client exited: %w", werr)
		case msg != "":
			c.err = fmt.Errorf("tmuxctl: control client exited: %s", msg)
		default:
			c.err = errors.New("tmuxctl: control client exited")
		}
	}
	failErr := ErrClosed
	if c.err != nil {
		failErr = fmt.Errorf("%w: %v", ErrClosed, c.err)
	}
	for _, r := range pending {
		r.done <- reply{err: failErr}
	}
	close(c.done)
}

// readLoop is the only reader of tmux's stdout. It must never block on
// anything but the read: if it stops draining, tmux stops reading the panes
// and the programs in them freeze.
func (c *Control) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, readBuffer)
	var (
		inBlock bool
		key     string // "<time> <number> <flags>" of the open block
		lines   []string
	)
	for {
		limit := maxNotifyLine
		if inBlock {
			limit = maxBlockLine
		}
		line, err := readLine(br, limit)
		if err != nil {
			return
		}
		if !inBlock {
			if rest, ok := strings.CutPrefix(line, "%begin "); ok {
				inBlock, key, lines = true, rest, nil
				continue
			}
			c.notify(line)
			continue
		}
		// A line only ends the block when its arguments equal the %begin's:
		// captured pane content may itself start with "%end".
		if rest, ok := strings.CutPrefix(line, "%end "); ok && rest == key {
			c.finishBlock(key, lines, false)
			inBlock = false
		} else if rest, ok := strings.CutPrefix(line, "%error "); ok && rest == key {
			c.finishBlock(key, lines, true)
			inBlock = false
		} else {
			lines = append(lines, line)
		}
	}
}

// readLine reads one line without its newline, keeping at most limit bytes and
// discarding the rest so an overlong line cannot desynchronise the reader.
func readLine(br *bufio.Reader, limit int) (string, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf) < limit {
			room := limit - len(buf)
			if len(chunk) > room {
				buf = append(buf, chunk[:room]...)
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case err == nil:
			return strings.TrimSuffix(string(buf), "\n"), nil
		case errors.Is(err, bufio.ErrBufferFull):
		default:
			return "", err
		}
	}
}

// finishBlock hands a completed reply block to the request it answers. Only
// blocks with flags 1 answer commands this client sent; flags 0 marks blocks
// from tmux's own queue (the attach command, hooks), which answer nobody. The
// attach reply is the one exception.
func (c *Control) finishBlock(key string, lines []string, isErr bool) {
	flags := key[strings.LastIndexByte(key, ' ')+1:]
	res := Result{Lines: lines}
	if isErr {
		res.Err = errors.New(strings.Join(lines, "\n"))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return
	}
	req := c.pending[0]
	if flags != "1" && !req.attach {
		return
	}
	if flags == "1" && req.attach {
		return
	}
	req.blocks = append(req.blocks, res)
	// tmux drops the rest of a command list after the first error, so a request
	// is complete after n blocks or at its first error.
	if len(req.blocks) < req.n && !isErr {
		return
	}
	c.pending = c.pending[1:]
	out := req.blocks
	for len(out) < req.n {
		out = append(out, Result{Err: ErrSkipped})
	}
	req.done <- reply{results: out}
}

// notify handles one line outside any block.
func (c *Control) notify(line string) {
	if !strings.HasPrefix(line, "%") {
		return
	}
	name, rest, _ := strings.Cut(line[1:], " ")
	if name == "output" || name == "extended-output" {
		pane, _, _ := strings.Cut(rest, " ")
		c.mu.Lock()
		ch := c.outputs[pane]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		return
	}
	ev := Event{Name: name, Args: strings.Fields(rest)}
	select {
	case c.events <- ev:
	default:
		// Full: drop the oldest. The reader is the only sender, so the second
		// send has room.
		select {
		case <-c.events:
		default:
		}
		select {
		case c.events <- ev:
		default:
		}
	}
}

// Run sends cmds as one request line and returns one Result per command, in
// order. Commands after the first failing one are not run and report
// ErrSkipped. A tmux error is reported in Result.Err, not as the error return.
// Run is safe for concurrent use.
func (c *Control) Run(ctx context.Context, cmds ...string) ([]Result, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	for _, cmd := range cmds {
		if strings.ContainsAny(cmd, "\n\x00") || strings.TrimSpace(cmd) == "" {
			return nil, fmt.Errorf("tmuxctl: invalid command %q", cmd)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req := &request{n: len(cmds), done: make(chan reply, 1)}
	line := strings.Join(cmds, " ; ") + "\n"

	c.sendMu.Lock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.sendMu.Unlock()
		return nil, ErrClosed
	}
	c.pending = append(c.pending, req)
	c.mu.Unlock()
	_, werr := io.WriteString(c.stdin, line)
	c.sendMu.Unlock()
	if werr != nil {
		// The request stays queued so alignment holds if tmux is still alive;
		// otherwise the reader fails it when the client exits.
		return nil, fmt.Errorf("%w: %v", ErrClosed, werr)
	}

	select {
	case r := <-req.done:
		return r.results, r.err
	case <-ctx.Done():
		// The reader still consumes this request's blocks when they arrive.
		return nil, ctx.Err()
	}
}

// Output returns a channel (capacity 1, coalescing) that gets a value whenever
// tmux reports output for pane. Calling it again for the same pane returns the
// same channel.
func (c *Control) Output(pane string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch, ok := c.outputs[pane]
	if !ok {
		ch = make(chan struct{}, 1)
		c.outputs[pane] = ch
	}
	return ch
}

// Events delivers every notification other than output. It is buffered; when
// full the oldest event is dropped.
func (c *Control) Events() <-chan Event { return c.events }

// Done is closed once the client process has exited for any reason.
func (c *Control) Done() <-chan struct{} { return c.done }

// Err says why the client exited. It is nil while the client runs and after a
// clean Close.
func (c *Control) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Close detaches: it closes tmux's stdin, waits briefly, then kills the
// process. It is idempotent and returns once every goroutine has stopped.
func (c *Control) Close() error {
	c.once.Do(func() {
		c.closing.Store(true)
		_ = c.stdin.Close()
		select {
		case <-c.done:
		case <-time.After(closeGrace):
			_ = c.cmd.Process.Kill()
		}
	})
	<-c.done
	return nil
}

// limitedBuffer keeps the first max bytes written to it.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
