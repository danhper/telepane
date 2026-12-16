package tmuxctl_test

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// printer prints first rows at once and, for every line typed, more rows.
func printer(first, more int) string {
	return fmt.Sprintf(`n=0; p() { i=0; while [ $i -lt $1 ]; do n=$((n+1)); printf '\033[3%%dmrow %%d\033[0m \033[1mb\033[0m\n' $((n%%8)) $n; i=$((i+1)); done; }
p %d; printf 'READY\n'; while read x; do p %d; printf 'MORE%%d\n' $n; done`, first, more)
}

func historySize(s *tmuxtest.Server, pane string) int {
	n, _ := strconv.Atoi(s.Display(pane, "#{history_size}"))
	return n
}

// oracleRow is the history row at index, counted from the oldest, as a
// one-shot capture-pane prints it.
func oracleRow(s *tmuxtest.Server, pane string, index int) string {
	y := strconv.Itoa(index - historySize(s, pane))
	return s.Run("capture-pane", "-p", "-e", "-N", "-t", pane, "-S", y, "-E", y)
}

func TestHistoryRowsByIndex(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(printer(100, 37))
	s.WaitForText(pane, "READY")
	c := attach(t, s, "main")
	size := historySize(s, pane)
	if size < 70 {
		t.Fatalf("history_size = %d, want most of the 100 rows", size)
	}

	idx := []int{0, 1, 2, size / 2, size - 2, size - 1, size, size + 5}
	h, err := c.History(ctxT(t), pane, idx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Size != size || h.Limit != 2000 || h.Cols != 80 || h.Rows != 24 {
		t.Fatalf("history = %+v, want size %d, limit 2000, 80x24", h, size)
	}
	if len(h.Lines) != len(idx) {
		t.Fatalf("%d rows for %d indices", len(h.Lines), len(idx))
	}
	for i, at := range idx {
		if at >= size {
			continue
		}
		if want := oracleRow(s, pane, at); string(h.Lines[i]) != want {
			t.Errorf("row %d = %q, want %q", at, h.Lines[i], want)
		}
	}
	if !strings.Contains(string(h.Lines[0]), "row 1\x1b[") || !strings.Contains(string(h.Lines[0]), "\x1b[1m") {
		t.Fatalf("the oldest row %q lacks its text or attributes", h.Lines[0])
	}

	// An index means the same row however much the pane has scrolled since.
	before, err := c.History(ctxT(t), pane, []int{3, size - 1})
	if err != nil {
		t.Fatal(err)
	}
	s.Run("send-keys", "-t", pane, "Enter")
	s.WaitForText(pane, "MORE137")
	after, err := c.History(ctxT(t), pane, []int{3, size - 1})
	if err != nil {
		t.Fatal(err)
	}
	if after.Size <= size {
		t.Fatalf("the history did not grow: %d then %d", size, after.Size)
	}
	for i := range before.Lines {
		if string(before.Lines[i]) != string(after.Lines[i]) {
			t.Errorf("row changed after the pane scrolled: %q then %q", before.Lines[i], after.Lines[i])
		}
	}
}

func TestHistoryErrors(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(printer(5, 1))
	s.WaitForText(pane, "READY")
	c := attach(t, s, "main")
	if _, err := c.History(ctxT(t), "%999", []int{0}); !errors.Is(err, tmuxctl.ErrNoPane) {
		t.Fatalf("History of a missing pane: %v, want ErrNoPane", err)
	}
	if _, err := c.History(ctxT(t), pane, []int{-1}); err == nil {
		t.Fatal("History accepted a negative index")
	}
	if _, err := c.History(ctxT(t), pane, make([]int, tmuxctl.MaxHistoryRows+1)); err == nil {
		t.Fatal("History accepted more rows than its limit")
	}
	h, err := c.History(ctxT(t), pane, nil)
	if err != nil || len(h.Lines) != 0 || h.Limit != 2000 {
		t.Fatalf("History with no indices = %+v, %v", h, err)
	}
}

func TestCaptureProbe(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := s.NewWindow(printer(60, 10))
	s.WaitForText(pane, "READY")
	c := attach(t, s, "main")
	size := historySize(s, pane)

	snap, err := c.CaptureProbe(ctxT(t), pane, size-1)
	if err != nil {
		t.Fatal(err)
	}
	if snap.HistorySize != size || snap.HistoryLimit != 2000 {
		t.Fatalf("history size and limit = %d, %d; want %d, 2000", snap.HistorySize, snap.HistoryLimit, size)
	}
	if want := oracleRow(s, pane, size-1); snap.ProbeIndex != size-1 || string(snap.Probe) != want {
		t.Fatalf("probe %d = %q, want row %d = %q", snap.ProbeIndex, snap.Probe, size-1, want)
	}
	// The screen is captured as without a probe.
	want := s.CaptureRows(pane)
	for y := range want {
		if string(snap.Lines[y]) != want[y] {
			t.Fatalf("row %d = %q, want %q", y, snap.Lines[y], want[y])
		}
	}

	// Past the end of the history there is nothing to compare with.
	snap, err = c.CaptureProbe(ctxT(t), pane, size)
	if err != nil {
		t.Fatal(err)
	}
	if snap.ProbeIndex != -1 || snap.Probe != nil {
		t.Fatalf("probe past the history = %d, %q", snap.ProbeIndex, snap.Probe)
	}
	if snap, err = c.Capture(ctxT(t), pane); err != nil || snap.ProbeIndex != -1 {
		t.Fatalf("Capture: probe index %d, %v", snap.ProbeIndex, err)
	}
}

// TestHistoryDropsATenthAtTheLimit pins down the tmux behaviour the
// scrollback tracker relies on to find its rows again.
func TestHistoryDropsATenthAtTheLimit(t *testing.T) {
	s := tmuxtest.Start(t)
	s.Run("set-option", "-g", "history-limit", "50")
	pane := s.NewWindow(printer(72, 1))
	s.WaitForText(pane, "READY")
	c := attach(t, s, "main")
	h, err := c.History(ctxT(t), pane, nil)
	if err != nil {
		t.Fatal(err)
	}
	if h.Limit != 50 || h.Size < 45 || h.Size > 50 {
		t.Fatalf("history = %+v, want a limit of 50 and a size within 5 of it", h)
	}
	prev := h.Size
	drops := 0
	for i := range 12 {
		s.Run("send-keys", "-t", pane, "Enter")
		s.WaitForText(pane, fmt.Sprintf("MORE%d", 73+i))
		h, err = c.History(ctxT(t), pane, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Each Enter scrolls three rows: its echo, the printed row and the
		// marker. A drop takes a tenth of the limit away.
		switch h.Size - prev {
		case 3:
		case 3 - 5:
			drops++
		default:
			t.Fatalf("history went from %d to %d rows after three new ones", prev, h.Size)
		}
		prev = h.Size
	}
	if drops == 0 {
		t.Fatal("tmux never dropped old rows")
	}
}
