// Command benchload is the program the benchmark runs in the remote tmux pane.
// It stands in for an agent TUI: raw mode, alternate screen, every typed byte
// echoed on an input row where the real cursor stays, and, with -rate N, a
// large region repainted continuously with new coloured text at about N bytes
// per second. Each repaint is a single write inside a synchronized update
// (CSI ? 2026 h ... CSI ? 2026 l).
//
// With -scroll N it stays on the main screen instead, as a shell or a
// line-oriented agent does: N new lines per second scroll up from above the
// input row, and the lines that leave the top go to the terminal's scrollback.
//
// -prefill N first prints N lines, so that the pane has a history before
// anything attaches to it.
//
// SIGUSR1 stops the stream and prints a final marker line; the benchmark uses
// it for the catch-up scenario. With -life D it exits by itself after D, so a
// pane started on a real machine for `bench probe` cannot be left behind.
//
// The repainted text uses only upper case letters and punctuation, never lower
// case letters, digits or '.', which are reserved for the benchmark's tokens.
// That is what lets the benchmark find a token in a stream full of repaints.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

// Marker is printed once the stream has been stopped by SIGUSR1.
const Marker = "zzfinal"

type screen struct {
	mu     sync.Mutex
	out    *os.File
	typed  []byte
	frame  int
	stream bool
}

func main() {
	rate := flag.Int("rate", 0, "repaint stream in bytes per second; 0 is a quiet screen")
	scroll := flag.Int("scroll", 0, "stay on the main screen and scroll this many new lines per second through it")
	prefill := flag.Int("prefill", 0, "with -scroll, print this many lines first")
	life := flag.Duration("life", 0, "exit after this long; 0 runs until ^C or ^D")
	flag.Parse()
	if err := run(*rate, *scroll, *prefill, *life); err != nil {
		fmt.Fprintln(os.Stderr, "benchload:", err)
		os.Exit(1)
	}
}

func run(rate, scroll, prefill int, life time.Duration) error {
	in, out := os.Stdin, os.Stdout
	old, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return err
	}
	defer func() { _ = term.Restore(int(in.Fd()), old) }()
	s := &screen{out: out, stream: rate > 0 || scroll > 0}
	// leave is what puts the terminal back.
	leave := "\x1b[?1049l"
	if scroll > 0 {
		leave = "\r\n"
		cols, rows := s.size()
		for n := 1; n <= prefill; n++ {
			s.write(s.line(cols, rows, n))
		}
	} else {
		s.write("\x1b[?1049h\x1b[2J")
	}
	defer s.write(leave)
	s.mu.Lock()
	s.echo()
	s.mu.Unlock()
	if life > 0 {
		time.AfterFunc(life, func() {
			// Holding the lock keeps the stream from writing after the
			// terminal has been restored.
			s.mu.Lock()
			s.write(leave)
			_ = term.Restore(int(in.Fd()), old)
			os.Exit(0)
		})
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGUSR1)
	quit := make(chan struct{})
	go func() {
		<-stop
		s.mu.Lock()
		s.stream = false
		s.marker()
		s.mu.Unlock()
	}()
	switch {
	case scroll > 0:
		go s.scrollLoop(scroll, quit)
	case rate > 0:
		go s.streamLoop(rate, quit)
	}
	buf := make([]byte, 256)
	for {
		n, err := in.Read(buf)
		if err != nil {
			close(quit)
			return nil
		}
		s.mu.Lock()
		for _, b := range buf[:n] {
			if b == 0x03 || b == 0x04 { // ^C, ^D
				s.mu.Unlock()
				close(quit)
				return nil
			}
			if b >= 0x20 && b < 0x7f {
				s.typed = append(s.typed, b)
			}
		}
		s.echo()
		s.mu.Unlock()
	}
}

func (s *screen) write(str string) { _, _ = s.out.WriteString(str) }

func (s *screen) size() (cols, rows int) {
	c, r, err := term.GetSize(int(s.out.Fd()))
	if err != nil || c < 10 || r < 5 {
		return 80, 24
	}
	return c, r
}

// echo redraws the input row and leaves the cursor at the end of the typed
// text. The caller holds s.mu.
func (s *screen) echo() {
	cols, rows := s.size()
	s.write(s.inputRow(cols, rows))
}

// inputRow is the escape sequence that draws the input row and parks the
// cursor after the text. It shows the most recent typed bytes.
func (s *screen) inputRow(cols, rows int) string {
	text := s.typed
	if max := cols - 6; len(text) > max {
		text = text[len(text)-max:]
	}
	return fmt.Sprintf("\x1b[%d;1H\x1b[2K> %s", rows, text)
}

func (s *screen) marker() {
	cols, rows := s.size()
	s.write(fmt.Sprintf("\x1b[1;1H\x1b[0m\x1b[K%s", Marker))
	s.write(s.inputRow(cols, rows))
}

const words = "ALPHA BRAVO CHARLIE DELTA ECHO FOXTROT GOLF HOTEL INDIA JULIET KILO LIMA MIKE NOVEMBER OSCAR PAPA QUEBEC ROMEO SIERRA TANGO UNIFORM VICTOR WHISKEY XRAY YANKEE ZULU # = + - | : ; , "

// paint builds one repaint of rows 0 .. rows-3: every row has a fresh run of
// coloured words, so that every repaint differs from the last in most cells.
func (s *screen) paint(cols, rows, frame int) string {
	var b strings.Builder
	b.WriteString("\x1b[?2026h")
	ws := strings.Fields(words)
	for y := 0; y < rows-2; y++ {
		fmt.Fprintf(&b, "\x1b[%d;1H", y+1)
		x := 0
		for i := 0; x < cols; i++ {
			w := ws[(frame*7+y*3+i*5)%len(ws)]
			if x+len(w) > cols {
				w = w[:cols-x]
			}
			fmt.Fprintf(&b, "\x1b[%dm%s", 31+(frame+y+i)%7, w)
			x += len(w)
			if x < cols {
				b.WriteByte(' ')
				x++
			}
		}
		b.WriteString("\x1b[0m")
	}
	b.WriteString(s.inputRow(cols, rows))
	b.WriteString("\x1b[?2026l")
	return b.String()
}

// line builds one new line of the scroll mode: it replaces the input row,
// which a line feed then moves up, and the input row is drawn again below.
func (s *screen) line(cols, rows, n int) string {
	var b strings.Builder
	b.WriteString("\x1b[?2026h")
	fmt.Fprintf(&b, "\x1b[%d;1H\x1b[2K", rows)
	ws := strings.Fields(words)
	for x, i := 0, 0; x < cols-1; i++ {
		w := ws[(n*7+i*5)%len(ws)]
		if x+len(w) > cols-1 {
			w = w[:cols-1-x]
		}
		fmt.Fprintf(&b, "\x1b[%dm%s ", 31+(n+i)%7, w)
		x += len(w) + 1
	}
	b.WriteString("\x1b[0m\r\n")
	b.WriteString(s.inputRow(cols, rows))
	b.WriteString("\x1b[?2026l")
	return b.String()
}

// scrollLoop adds perSecond lines a second.
func (s *screen) scrollLoop(perSecond int, quit <-chan struct{}) {
	start := time.Now()
	for n := 1; ; n++ {
		s.mu.Lock()
		if !s.stream {
			s.mu.Unlock()
			return
		}
		cols, rows := s.size()
		s.write(s.line(cols, rows, n))
		s.mu.Unlock()
		due := start.Add(time.Duration(float64(n) / float64(perSecond) * float64(time.Second)))
		select {
		case <-quit:
			return
		case <-time.After(time.Until(due)):
		}
	}
}

// streamLoop repaints at about rate bytes per second on average: after each write
// it sleeps until the bytes written so far no longer run ahead of the clock.
func (s *screen) streamLoop(rate int, quit <-chan struct{}) {
	start := time.Now()
	written := 0
	for {
		s.mu.Lock()
		if !s.stream {
			s.mu.Unlock()
			return
		}
		cols, rows := s.size()
		p := s.paint(cols, rows, s.frame)
		s.frame++
		s.write(p)
		s.mu.Unlock()
		written += len(p)
		due := start.Add(time.Duration(float64(written) / float64(rate) * float64(time.Second)))
		select {
		case <-quit:
			return
		case <-time.After(time.Until(due)):
		}
	}
}
