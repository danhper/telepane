package tmuxctl_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tmuxtest"
)

// denseScreen fills a pane with rows that change colour and attributes about
// forty times each, as a busy TUI does.
const denseScreen = `
i=0
while [ $i -lt 90 ]; do
  j=0
  while [ $j -lt 14 ]; do
    printf '\033[3%dm\033[4%dmword%d \033[0m\033[1mbold \033[0;4mul\033[0m ' $((j%8)) $(((j+3)%8)) $j
    j=$((j+1))
  done
  printf '\n'
  i=$((i+1))
done
printf 'END'
exec sleep 600`

// BenchmarkCapture measures one capture of a full, densely coloured screen:
// the round trip the frame loop makes for every frame. Run it with
//
//	go test -run '^$' -bench Capture ./internal/tmuxctl
func BenchmarkCapture(b *testing.B) {
	for _, size := range []struct{ cols, rows int }{{100, 30}, {200, 50}, {250, 70}} {
		b.Run(fmt.Sprintf("%dx%d", size.cols, size.rows), func(b *testing.B) {
			s := tmuxtest.Start(b)
			pane := s.NewSession("bench", size.cols, size.rows, denseScreen)
			s.WaitForText(pane, "END")
			c := attach(b, s, "bench")
			ctx := context.Background()
			b.ResetTimer()
			for b.Loop() {
				snap, err := c.Capture(ctx, pane)
				if err != nil {
					b.Fatal(err)
				}
				if len(snap.Lines) != size.rows {
					b.Fatalf("captured %d rows, want %d", len(snap.Lines), size.rows)
				}
			}
		})
	}
}

// BenchmarkHistory measures one request for 128 densely coloured rows of a
// pane's history: what the scrollback sync asks for, at most, per frame.
//
//	go test -run '^$' -bench History ./internal/tmuxctl
func BenchmarkHistory(b *testing.B) {
	for _, cols := range []int{100, 250} {
		b.Run(fmt.Sprintf("%dcols", cols), func(b *testing.B) {
			s := tmuxtest.Start(b)
			pane := s.NewSession("bench", cols, 30, strings.Replace(denseScreen, "-lt 90", "-lt 400", 1))
			s.WaitForText(pane, "END")
			c := attach(b, s, "bench")
			ctx := context.Background()
			idx := make([]int, 128)
			for i := range idx {
				idx[i] = 100 + i
			}
			b.ResetTimer()
			for b.Loop() {
				h, err := c.History(ctx, pane, idx)
				if err != nil {
					b.Fatal(err)
				}
				if h.Size < 300 || len(h.Lines[127]) == 0 {
					b.Fatalf("history of %d rows, last row %q", h.Size, h.Lines[127])
				}
			}
		})
	}
}
