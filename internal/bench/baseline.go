package bench

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/creack/pty"
	"golang.org/x/term"
)

// The baseline is what ssh + `tmux attach` does without the crypto: a byte
// stream. RunSSHD plays the remote end, running a tmux client in a pty and
// copying its bytes to and from one TCP connection; RunSSH plays the local end,
// copying the terminal it runs in to the same connection. Go sets TCP_NODELAY
// on TCP connections, as ssh does for interactive sessions, and both sides copy
// with the same 32 kB buffers and no flush delay.

// RunSSHD listens on addr, prints "listening HOST:PORT" on stdout and serves
// one connection: tmux -S socket attach -t session in a Cols x Rows pty.
func RunSSHD(addr, socket, session string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	fmt.Printf("listening %s\n", ln.Addr())
	conn, err := ln.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = ln.Close()

	cmd := exec.Command("tmux", "-S", socket, "attach-session", "-t", session)
	cmd.Env = append(cleanEnv(), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: Cols, Rows: Rows})
	if err != nil {
		return err
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = f.Close()
		_ = cmd.Wait()
	}()
	return pipe(conn, f)
}

// RunSSH is the local end: stdin and stdout, which must be a terminal, go to
// and from the connection to addr.
func RunSSH(addr string) error {
	old, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return err
	}
	defer func() { _ = term.Restore(int(os.Stdin.Fd()), old) }()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	return pipe(conn, readWriter{os.Stdin, os.Stdout})
}

type readWriter struct {
	io.Reader
	io.Writer
}

// pipe copies both ways until either direction ends.
func pipe(conn net.Conn, rw io.ReadWriter) error {
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); _, err := io.Copy(rw, conn); errs <- err }()
	go func() { defer wg.Done(); _, err := io.Copy(conn, rw); errs <- err }()
	err := <-errs
	_ = conn.Close()
	return err
}

// cleanEnv is the environment without TMUX, so that a tmux client never thinks
// it is nested in the developer's session.
func cleanEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "TMUX=") || strings.HasPrefix(e, "TMUX_PANE=") {
			continue
		}
		env = append(env, e)
	}
	return env
}

// startSSHD starts the remote end as a child process and returns its address.
func startSSHD(self, socket, session string) (*exec.Cmd, string, error) {
	cmd := exec.Command(self, "sshd", "-listen", "127.0.0.1:0", "-socket", socket, "-session", session)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, "", fmt.Errorf("sshd did not start: %w", err)
	}
	return cmd, strings.TrimSpace(strings.TrimPrefix(line, "listening ")), nil
}
