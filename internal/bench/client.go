package bench

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// Terminal size of every measured client, and so of the remote pane.
const (
	Cols = 100
	Rows = 30
)

// syncBegin opens every paint of `telepane attach`, and every repaint of the
// load program, so counting it counts paints.
const syncBegin = "\x1b[?2026h"

type chunk struct {
	at   time.Time
	text []byte // filtered, never empty
}

// Client runs a command in a pseudo-terminal, the way a terminal emulator
// would, types into it and watches what it prints. Both measured paths are
// driven through one: `telepane attach`, and the baseline's local end.
type Client struct {
	cmd *exec.Cmd
	pty *os.File

	mu      sync.Mutex
	pending []chunk
	wake    chan struct{}
	bytes   atomic.Int64
	paints  atomic.Int64
	done    chan struct{}
}

// StartClient starts cmd in a Cols x Rows pty and begins reading its output.
func StartClient(cmd *exec.Cmd) (*Client, error) {
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: Cols, Rows: Rows})
	if err != nil {
		return nil, err
	}
	c := &Client{cmd: cmd, pty: f, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go c.read()
	return c, nil
}

func (c *Client) read() {
	defer close(c.done)
	var f Filter
	buf := make([]byte, 64<<10)
	// tail holds the end of the previous read, where a syncBegin that the read
	// boundary split would start.
	var tail []byte
	for {
		n, err := c.pty.Read(buf)
		if n > 0 {
			at := time.Now()
			c.bytes.Add(int64(n))
			tail = append(tail, buf[:n]...)
			c.paints.Add(int64(bytes.Count(tail, []byte(syncBegin))))
			tail = append(tail[:0], tail[max(len(tail)-len(syncBegin)+1, 0):]...)
			if text := f.Append(nil, buf[:n]); len(text) > 0 {
				c.mu.Lock()
				c.pending = append(c.pending, chunk{at, text})
				c.mu.Unlock()
				select {
				case c.wake <- struct{}{}:
				default:
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// Ready waits until the command has printed something and put the terminal
// into raw mode.
func (c *Client) Ready(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c.bytes.Load() > 0 && ptyRaw(c.pty) {
			return nil
		}
		select {
		case <-c.done:
			return errors.New("client exited before it was ready")
		case <-time.After(20 * time.Millisecond):
		}
	}
	return errors.New("client was not ready in time")
}

// Paints is the number of paints seen so far: synchronized updates begun.
func (c *Client) Paints() int64 { return c.paints.Load() }

// Drain discards everything received so far.
func (c *Client) Drain() {
	c.mu.Lock()
	c.pending = nil
	c.mu.Unlock()
	select {
	case <-c.wake:
	default:
	}
}

// Await waits until the filtered output contains want, and returns when the
// read that completed it returned. It consumes what it reads.
func (c *Client) Await(want string, timeout time.Duration) (time.Time, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var acc []byte
	for {
		c.mu.Lock()
		got := c.pending
		c.pending = nil
		c.mu.Unlock()
		for _, ch := range got {
			acc = append(acc, ch.text...)
			if bytes.Contains(acc, []byte(want)) {
				return ch.at, true
			}
			// A match can only start within the last len(want)-1 bytes.
			if keep := len(want) - 1; len(acc) > keep {
				acc = append(acc[:0], acc[len(acc)-keep:]...)
			}
		}
		select {
		case <-c.wake:
		case <-c.done:
			return time.Time{}, false
		case <-deadline.C:
			return time.Time{}, false
		}
	}
}

// Write sends bytes to the command as typed input.
func (c *Client) Write(p []byte) error {
	_, err := c.pty.Write(p)
	return err
}

// Close stops the command and waits for it.
func (c *Client) Close() {
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Signal(syscall.SIGTERM)
	}
	t := time.AfterFunc(2*time.Second, func() { _ = c.cmd.Process.Kill() })
	_ = c.pty.Close()
	_ = c.cmd.Wait()
	t.Stop()
	<-c.done
}

// Typist types tokens at a human pace. Two typists made with the same seed
// type with identical timing, so both paths see the same pace.
type Typist struct {
	rng      *rand.Rand
	Interkey time.Duration // mean time between bytes
	Gap      time.Duration // mean idle time after a token
}

// NewTypist makes a typist with a fixed seed.
func NewTypist() *Typist {
	return &Typist{rng: rand.New(rand.NewPCG(7, 11)), Interkey: 90 * time.Millisecond, Gap: 300 * time.Millisecond}
}

func (t *Typist) jitter(d time.Duration) time.Duration {
	return d - d/4 + time.Duration(t.rng.Int64N(int64(d/2)+1))
}

// Sample types one token and returns the latency of its last byte. ok is false
// when the token did not show within timeout.
func (t *Typist) Sample(c *Client, token string, timeout time.Duration) (latency time.Duration, ok bool, err error) {
	c.Drain()
	for i := 0; i < len(token)-1; i++ {
		if err := c.Write([]byte{token[i]}); err != nil {
			return 0, false, err
		}
		time.Sleep(t.jitter(t.Interkey))
	}
	t0 := time.Now()
	if err := c.Write([]byte{token[len(token)-1]}); err != nil {
		return 0, false, err
	}
	at, ok := c.Await(token, timeout)
	time.Sleep(t.jitter(t.Gap))
	if !ok {
		return 0, false, nil
	}
	return at.Sub(t0), true, nil
}

// Token is the n-th unique token of a run: a letter, three digits and a dot.
func Token(letter byte, n int) string {
	return fmt.Sprintf("%c%03d.", letter, n%1000)
}
