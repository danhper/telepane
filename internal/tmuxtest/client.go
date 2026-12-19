package tmuxtest

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/creack/pty"
)

// Client is a regular (non-control) tmux client attached through a
// pseudo-terminal, standing in for a terminal window on the host. tmux sizes
// windows after such clients, and typing into one makes it the "latest"
// client.
type Client struct {
	s      *Server
	pty    *os.File
	cmd    *exec.Cmd
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	out    bytes.Buffer
}

// AttachClient attaches a regular client of the given terminal size to a
// session. With the status line on, the window is one row shorter than rows.
// The client is detached when the test ends.
func (s *Server) AttachClient(session string, cols, rows int) *Client {
	s.t.Helper()
	before := s.regularClients()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := s.Target.Command(ctx, "attach-session", "-t", session)
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		cancel()
		s.t.Fatalf("tmuxtest: attach client: %v", err)
	}
	c := &Client{s: s, pty: f, cmd: cmd, cancel: cancel, done: make(chan struct{})}
	// tmux blocks when the terminal it draws on is not read.
	go func() {
		defer close(c.done)
		buf := make([]byte, 4096)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				c.mu.Lock()
				_, _ = c.out.Write(buf[:n])
				c.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	s.t.Cleanup(c.Close)
	s.Eventually("regular client to attach", func() bool { return s.regularClients() > before })
	return c
}

// Output returns the raw bytes tmux has drawn to this client's terminal so far.
func (c *Client) Output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (s *Server) regularClients() int {
	out, err := s.TryRun("list-clients", "-F", "#{client_control_mode}")
	if err != nil {
		return 0
	}
	n := 0
	for line := range strings.SplitSeq(out, "\n") {
		if line == "0" {
			n++
		}
	}
	return n
}

// Type sends bytes as if typed at the client's terminal.
func (c *Client) Type(data string) {
	c.s.t.Helper()
	if _, err := c.pty.WriteString(data); err != nil {
		c.s.t.Fatalf("tmuxtest: type: %v", err)
	}
}

// Resize changes the size of the client's terminal.
func (c *Client) Resize(cols, rows int) {
	c.s.t.Helper()
	if err := pty.Setsize(c.pty, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}); err != nil {
		c.s.t.Fatalf("tmuxtest: resize: %v", err)
	}
}

// Close detaches the client. It is safe to call more than once.
func (c *Client) Close() {
	c.cancel()
	_ = c.pty.Close()
	_ = c.cmd.Wait()
	<-c.done
}
