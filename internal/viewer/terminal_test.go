package viewer

import (
	"io"
	"os"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestOSTerminal(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 91, Rows: 23}); err != nil {
		t.Fatal(err)
	}
	tm, err := OSTerminal(slave, slave)
	if err != nil {
		t.Fatal(err)
	}
	defer tm.(io.Closer).Close()

	cols, rows, err := tm.Size()
	if err != nil || cols != 91 || rows != 23 {
		t.Fatalf("Size = %d, %d, %v", cols, rows, err)
	}

	fd := int(slave.Fd())
	before, err := term.GetState(fd)
	if err != nil {
		t.Fatal(err)
	}
	restore, err := tm.MakeRaw()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := term.GetState(fd)
	if err != nil {
		t.Fatal(err)
	}
	if *raw == *before {
		t.Fatal("MakeRaw changed nothing")
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	after, err := term.GetState(fd)
	if err != nil {
		t.Fatal(err)
	}
	if *after != *before {
		t.Fatal("restore did not bring back the termios state")
	}

	// Typed bytes arrive in raw mode and output reaches the master.
	restore, err = tm.MakeRaw()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restore() }()
	if _, err := master.Write([]byte("\x03a")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(tm, buf); err != nil || string(buf) != "\x03a" {
		t.Fatalf("read %q, %v", buf, err)
	}
	if _, err := tm.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 2)
	if _, err := io.ReadFull(master, out); err != nil || string(out) != "hi" {
		t.Fatalf("master read %q, %v", out, err)
	}
}

func TestOSTerminalResized(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	tm, err := OSTerminal(slave, slave)
	if err != nil {
		t.Fatal(err)
	}
	defer tm.(io.Closer).Close()
	// Two signals in a row coalesce into one value and never block.
	p, _ := os.FindProcess(os.Getpid())
	for range 2 {
		if err := p.Signal(sigwinch); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-tm.Resized():
	case <-time.After(waitFor):
		t.Fatal("no resize notification")
	}
}

func TestOSTerminalNeedsTerminal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := OSTerminal(r, w); err == nil {
		t.Fatal("OSTerminal accepted a pipe")
	}
	master, slave, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	if _, err := OSTerminal(slave, w); err == nil {
		t.Fatal("OSTerminal accepted a piped stdout")
	}
}
