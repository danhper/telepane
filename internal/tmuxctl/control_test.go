package tmuxctl_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

func TestAttachUnknownSession(t *testing.T) {
	s := tmuxtest.Start(t)
	_, err := tmuxctl.Attach(ctxT(t), s.Target, "nosuch")
	if err == nil || !strings.Contains(err.Error(), "nosuch") {
		t.Fatalf("Attach = %v, want an error naming the session", err)
	}
}

func TestRunReplies(t *testing.T) {
	s := tmuxtest.Start(t)
	c := attach(t, s, "main")
	res, err := c.Run(ctxT(t),
		"display-message -p one",
		"display-message -p -t %99 two",
		"display-message -p three")
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 || res[0].Lines[0] != "one" || res[1].Err != nil {
		t.Fatalf("results = %+v", res)
	}
	// A failing command stops its request; the later one is reported skipped.
	res, err = c.Run(ctxT(t), "capture-pane -p -t %99", "display-message -p x")
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), "can't find pane") {
		t.Fatalf("res[0] = %+v", res[0])
	}
	if !errors.Is(res[1].Err, tmuxctl.ErrSkipped) {
		t.Fatalf("res[1] = %+v, want ErrSkipped", res[1])
	}
	// A parse error is one error block for the whole line.
	res, err = c.Run(ctxT(t), "nosuchcommand", "display-message -p x")
	if err != nil || res[0].Err == nil || !errors.Is(res[1].Err, tmuxctl.ErrSkipped) {
		t.Fatalf("parse error: %+v %v", res, err)
	}
	// The stream is still aligned afterwards.
	if got := run(t, c, "display-message -p after"); got[0] != "after" {
		t.Fatalf("got %q", got)
	}
}

func TestRunBlockContentLookingLikeGuards(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`printf '%%end 1 2 1\n%%error 1 2 1\nok\n'; sleep 600`)
	s.WaitForText(pane, "ok")
	c := attach(t, s, "main")
	res, err := c.Run(ctxT(t), "capture-pane -p -t "+pane+" -S 0 -E 2")
	if err != nil || res[0].Err != nil {
		t.Fatalf("%v %+v", err, res)
	}
	if got := strings.Join(res[0].Lines, "|"); !strings.HasPrefix(got, "%end 1 2 1|%error 1 2 1|ok") {
		t.Fatalf("lines = %q", got)
	}
}

func TestRunConcurrentAndCancelled(t *testing.T) {
	s := tmuxtest.Start(t)
	c := attach(t, s, "main")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			want := fmt.Sprintf("v%d", i)
			res, err := c.Run(ctxT(t), "display-message -p "+want, "display-message -p "+want+"b")
			if err != nil || res[0].Lines[0] != want || res[1].Lines[0] != want+"b" {
				t.Errorf("request %d: %v %+v", i, err, res)
			}
		})
	}
	wg.Wait()

	// A cancelled Run must not misalign later replies.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Run(ctx, "display-message -p cancelled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	for range 50 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Microsecond)
		_, _ = c.Run(ctx, "display-message -p abandoned")
		cancel()
	}
	if got := run(t, c, "display-message -p aligned"); got[0] != "aligned" {
		t.Fatalf("got %q", got)
	}
}

func TestCloseAndErrClosed(t *testing.T) {
	s := tmuxtest.Start(t)
	c := attach(t, s, "main")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("Done not closed after Close")
	}
	if c.Err() != nil {
		t.Fatalf("Err = %v after clean close", c.Err())
	}
	if _, err := c.Run(ctxT(t), "display-message -p x"); !errors.Is(err, tmuxctl.ErrClosed) {
		t.Fatalf("Run after Close = %v", err)
	}
}

func TestClientExitsWhenServerDies(t *testing.T) {
	s := tmuxtest.Start(t)
	s.NewSession("other", 80, 24, "sleep 600")
	c := attach(t, s, "other")
	s.Run("kill-session", "-t", "other")
	select {
	case <-c.Done():
	case <-time.After(tmuxtest.Timeout):
		t.Fatal("Done never closed after the session was killed")
	}
	if c.Err() == nil {
		t.Fatal("Err should say why the client exited")
	}
	if _, err := c.Run(ctxT(t), "display-message -p x"); !errors.Is(err, tmuxctl.ErrClosed) {
		t.Fatalf("Run = %v", err)
	}
}

func TestOutputAndEvents(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`read x; echo got; sleep 600`)
	c := attach(t, s, "main")
	out := c.Output(pane)
	if c.Output(pane) != out {
		t.Fatal("Output should return the same channel")
	}
	s.Run("send-keys", "-t", pane, "go", "Enter")
	tmuxtest.Eventually(t, "output notification", func() bool {
		select {
		case <-out:
			return true
		default:
			return false
		}
	})
	s.Run("new-window", "-d", "sleep 600")
	tmuxtest.Eventually(t, "a window event", func() bool {
		for {
			select {
			case ev := <-c.Events():
				if ev.Name == "window-add" && len(ev.Args) == 1 {
					return true
				}
			default:
				return false
			}
		}
	})
}

// A client nobody reads from must not stall the programs in the panes: if the
// reader stopped draining, tmux would stop reading the pane.
func TestNeverStallsTmux(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(`i=0; while :; do i=$((i+1)); echo "count $i"; done`)
	c := attach(t, s, "main")
	_ = c.Output(pane) // registered but never read

	// The newest line may be half written, so the largest counter among the
	// lines above it is the progress measure.
	count := func() int {
		lines := strings.Split(s.CaptureText(pane), "\n")
		best := 0
		for _, l := range lines[:max(len(lines)-1, 0)] {
			var n int
			if _, err := fmt.Sscanf(l, "count %d", &n); err == nil {
				best = max(best, n)
			}
		}
		return best
	}
	time.Sleep(time.Second)
	a := count()
	start := time.Now()
	if got := run(t, c, "display-message -p alive"); got[0] != "alive" {
		t.Fatal(got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Run took %v while the pane floods output", d)
	}
	time.Sleep(time.Second)
	b := count()
	if b <= a {
		t.Fatalf("counter stuck at %d then %d: tmux stopped reading the pane", a, b)
	}
}

// TestStalledServerWriteEnds checks that a request that cannot be written
// because tmux stopped reading ends with its context, and that later requests
// do not wait behind it.
func TestStalledServerWriteEnds(t *testing.T) {
	s := tmuxtest.Start(t)
	pid, err := strconv.Atoi(s.Display("main:", "#{pid}"))
	if err != nil {
		t.Fatal(err)
	}
	c := attach(t, s, "main")
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// Runs before the server is killed at the end of the test.
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })

	// Requests abandoned when their context ends pile up in tmux's stdin; a
	// request must still end with its context, and once tmux has left a
	// megabyte unread the client is ended.
	big := "display-message -p " + strings.Repeat("x", 100_000)
	for i := 0; ; i++ {
		begin := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err := c.Run(ctx, big)
		cancel()
		if err == nil {
			t.Fatalf("request %d to a stopped server succeeded", i)
		}
		if d := time.Since(begin); d > 2*time.Second {
			t.Fatalf("request %d took %v", i, d)
		}
		if errors.Is(err, tmuxctl.ErrClosed) {
			break
		}
		if i > 20 {
			t.Fatalf("still accepting requests after %d unread ones", i)
		}
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the client whose write blocked was not ended")
	}
	if _, err := c.Run(ctxT(t), "display-message -p x"); !errors.Is(err, tmuxctl.ErrClosed) {
		t.Fatalf("Run after the client ended = %v, want ErrClosed", err)
	}
}

func TestRunRejectsHugeRequest(t *testing.T) {
	s := tmuxtest.Start(t)
	c := attach(t, s, "main")
	if _, err := c.Run(ctxT(t), "display-message -p "+strings.Repeat("x", 200_000)); err == nil {
		t.Fatal("a 200 kB request was accepted")
	}
	run(t, c, "display-message -p still-fine")
}
