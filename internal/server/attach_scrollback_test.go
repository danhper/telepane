package server

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// attachScrollback connects a viewer that keeps lines rows of scrollback.
func attachScrollback(t *testing.T, s *tmuxtest.Server, pane string, lines int, readOnly bool) *viewer {
	t.Helper()
	v, ack, err := connect(t, s, &wire.Hello{
		Kind: wire.KindAttach, Host: "client", Version: "test",
		Attach: &wire.AttachParams{Pane: pane, Cols: 80, Rows: 24, ReadOnly: readOnly, Scrollback: lines},
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if ack.Scrollback != (lines > 0) {
		t.Fatalf("HelloAck.Scrollback = %v for a viewer that asked for %d lines", ack.Scrollback, lines)
	}
	return v
}

// remoteHistory returns the text of the rows of pane's history.
func remoteHistory(s *tmuxtest.Server, pane string) []string {
	size, _ := strconv.Atoi(s.Display(pane, "#{history_size}"))
	if size == 0 {
		return []string{}
	}
	rows := strings.Split(s.Run("capture-pane", "-p", "-t", pane, "-S", "-", "-E", "-1"), "\n")
	rows = rows[:min(len(rows), size)]
	for i := range rows {
		rows[i] = strings.TrimRight(rows[i], " ")
	}
	return rows
}

var escapeRe = regexp.MustCompile(`\x1b\[[0-9;:?]*[A-Za-z]|\x1b\][^\x1b]*\x1b\\`)

// scrollbackRows returns the text of the rows the viewer holds.
func (v *viewer) scrollbackRows() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]string, len(v.scrollback))
	for i, r := range v.scrollback {
		out[i] = strings.TrimRight(escapeRe.ReplaceAllString(r, ""), " ")
	}
	return out
}

// styledRows returns how many rows the viewer holds carry attributes.
func (v *viewer) styledRows() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for _, r := range v.scrollback {
		if strings.Contains(r, "\x1b[3") {
			n++
		}
	}
	return n
}

// history returns how many frames carried history rows and how many told the
// viewer to drop its scrollback.
func (v *viewer) history() (carriers, resets int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, r := range v.log {
		if r.history > 0 {
			carriers++
		}
		if r.reset {
			resets++
		}
	}
	return carriers, resets
}

func (v *viewer) waitScrollback(s *tmuxtest.Server, pane string) {
	v.t.Helper()
	var got, want []string
	v.t.Cleanup(func() {
		if v.t.Failed() {
			v.t.Logf("the viewer holds %d rows, the history %d; last rows:\n viewer %q\n remote %q",
				len(got), len(want), got[max(0, len(got)-3):], want[max(0, len(want)-3):])
		}
	})
	tmuxtest.Eventually(v.t, "the viewer's scrollback to match the history of "+pane, func() bool {
		want, got = remoteHistory(s, pane), v.scrollbackRows()
		return slices.Equal(got, want)
	})
}

// printer is a pane that prints first rows at once and then, for every line
// typed into it, more rows.
func printer(s *tmuxtest.Server, name string, first, more int) string {
	script := fmt.Sprintf(`n=0; p() { i=0; while [ $i -lt $1 ]; do n=$((n+1)); printf '\033[3%%dmrow %%d\033[0m text\n' $((n%%8)) $n; i=$((i+1)); done; }
p %d; printf 'READY\n'; while read x; do p %d; printf 'MORE\n'; done`, first, more)
	pane := s.NewSession(name, 80, 24, script)
	s.WaitForText(pane, "READY")
	return pane
}

func TestHistoryInFrames(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := printer(s, "hist", 400, 30)
	v := attachScrollback(t, s, pane, 1000, false)
	v.waitScrollback(s, pane)
	if n := v.styledRows(); n < 300 {
		t.Fatalf("%d history rows carry their colour, want all but the few plain ones", n)
	}
	if first := v.frame(0); !first.reset || !first.full {
		t.Fatalf("the first frame must be full and start the scrollback: %+v", first)
	}
	carriers, resets := v.history()
	if resets != 1 {
		t.Fatalf("%d frames reset the scrollback, want only the first", resets)
	}
	// More than one frame: a frame carries a bounded amount of history, and
	// the ones after the first changed nothing on the screen.
	if carriers < 2 {
		t.Fatalf("%d frames carried the 377 rows of history, want several", carriers)
	}

	// Rows that scroll off while the viewer watches follow.
	typeIn(s, pane, "")
	s.WaitForText(pane, "MORE")
	v.waitMatch(s, pane, true)
	v.waitScrollback(s, pane)
	if _, resets := v.history(); resets != 1 {
		t.Fatalf("%d resets after rows were added, want still 1", resets)
	}
	if err := v.close(); err != nil {
		t.Fatalf("ServeAttach: %v", err)
	}
}

func TestHistoryOnlyWhenAskedFor(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := printer(s, "hist", 100, 30)
	v := attachScrollback(t, s, pane, 0, false)
	v.waitMatch(s, pane, true)
	typeIn(s, pane, "")
	s.WaitForText(pane, "MORE")
	v.waitMatch(s, pane, true)
	if carriers, resets := v.history(); carriers != 0 || resets != 0 {
		t.Fatalf("%d frames with history and %d resets for a viewer that asked for none", carriers, resets)
	}
}

func TestHistoryWaitsForTheAcknowledgement(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := printer(s, "hist", 1500, 1)
	v, _, err := connect(t, s, &wire.Hello{
		Kind: wire.KindAttach, Host: "client", Version: "test",
		Attach: &wire.AttachParams{Pane: pane, Cols: 80, Rows: 24, Scrollback: 5000},
	})
	if err != nil {
		t.Fatal(err)
	}
	v.autoAck.Store(false)
	v.waitFrames(1)
	// The screen keeps changing, so frames keep coming, but history must not
	// pile up on a link that has not delivered the last batch.
	for range 3 {
		typeIn(s, pane, "")
		time.Sleep(150 * time.Millisecond)
	}
	if carriers, _ := v.history(); carriers > 1 {
		t.Fatalf("%d frames carried history although none was acknowledged, want at most 1", carriers)
	}
	v.autoAck.Store(true)
	v.send(&wire.Ack{Frame: uint64(v.frames())})
	v.waitScrollback(s, pane)
}

func TestHistoryOfAReadOnlyViewerStartsOverWhenItResizes(t *testing.T) {
	setTiming(t, &resyncDelay, 50*time.Millisecond)
	s := tmuxtest.Start(t)
	pane := printer(s, "hist", 200, 5)
	v := attachScrollback(t, s, pane, 1000, true)
	v.waitScrollback(s, pane)

	// The viewer's terminal changed size: whatever it did to its scrollback,
	// it is told to drop it and gets the history again.
	v.send(&wire.Resize{Cols: 70, Rows: 20})
	tmuxtest.Eventually(t, "a second reset", func() bool {
		_, resets := v.history()
		return resets == 2
	})
	v.waitScrollback(s, pane)
	if got := paneSize(s, pane); got != "80x24" {
		t.Fatalf("a read-only viewer resized the pane to %s", got)
	}
}

func TestHistoryAfterTheRemoteClearsIt(t *testing.T) {
	s := tmuxtest.Start(t)
	pane := printer(s, "hist", 300, 40)
	v := attachScrollback(t, s, pane, 1000, false)
	v.waitScrollback(s, pane)

	s.Run("clear-history", "-t", pane)
	typeIn(s, pane, "")
	s.WaitForText(pane, "MORE")
	v.waitScrollback(s, pane)
	rows := v.scrollbackRows()
	if len(rows) == 0 || len(rows) > 60 || !strings.Contains(rows[len(rows)-1], "row ") {
		t.Fatalf("after clear-history the viewer holds %d rows, want only the few printed since", len(rows))
	}
	if _, resets := v.history(); resets != 2 {
		t.Fatalf("%d resets, want 2", resets)
	}
}
