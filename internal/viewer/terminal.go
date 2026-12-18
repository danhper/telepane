package viewer

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/term"
)

// Terminal is the local terminal the viewer draws on.
type Terminal interface {
	io.Reader // raw bytes typed by the user
	io.Writer
	// Size returns the terminal size in columns and rows.
	Size() (cols, rows int, err error)
	// MakeRaw puts the terminal in raw mode and returns the function that
	// restores the previous mode.
	MakeRaw() (restore func() error, err error)
	// Resized gets a value, coalescing repeats, when the size may have changed.
	Resized() <-chan struct{}
}

type osTerminal struct {
	in, out *os.File

	sigs    chan os.Signal
	resized chan struct{}
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

// OSTerminal is the real terminal on in and out. It fails if either is not a
// terminal. Resized is driven by SIGWINCH. The returned Terminal also
// implements io.Closer, which stops the signal handling.
func OSTerminal(in, out *os.File) (Terminal, error) {
	if !term.IsTerminal(int(in.Fd())) {
		return nil, errors.New("stdin is not a terminal")
	}
	if !term.IsTerminal(int(out.Fd())) {
		return nil, errors.New("stdout is not a terminal")
	}
	t := &osTerminal{
		in: in, out: out,
		sigs:    make(chan os.Signal, 1),
		resized: make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	signal.Notify(t.sigs, syscall.SIGWINCH)
	go t.watch()
	return t, nil
}

func (t *osTerminal) watch() {
	defer close(t.done)
	for {
		select {
		case <-t.sigs:
			select {
			case t.resized <- struct{}{}:
			default:
			}
		case <-t.stop:
			return
		}
	}
}

// Close stops listening for SIGWINCH.
func (t *osTerminal) Close() error {
	t.once.Do(func() {
		signal.Stop(t.sigs)
		close(t.stop)
	})
	<-t.done
	return nil
}

func (t *osTerminal) Read(p []byte) (int, error)  { return t.in.Read(p) }
func (t *osTerminal) Write(p []byte) (int, error) { return t.out.Write(p) }

func (t *osTerminal) Size() (int, int, error) {
	cols, rows, err := term.GetSize(int(t.out.Fd()))
	if err != nil {
		cols, rows, err = term.GetSize(int(t.in.Fd()))
	}
	return cols, rows, err
}

func (t *osTerminal) MakeRaw() (func() error, error) {
	fd := int(t.in.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	return func() error { return term.Restore(fd, old) }, nil
}

func (t *osTerminal) Resized() <-chan struct{} { return t.resized }
