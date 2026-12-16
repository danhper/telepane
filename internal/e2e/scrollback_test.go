package e2e

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxtest"
)

// The programs in these tests run on the remote pane's main screen, as a
// shell does: what scrolls off the top goes to the pane's history, and the
// local pane's history must end up holding the same rows.

// fullText returns the history and the screen of a pane as rows of text,
// without the blank rows below the last used one.
func fullText(s *tmuxtest.Server, pane string) []string {
	out, err := s.TryRun("capture-pane", "-p", "-t", pane, "-S", "-", "-E", "-")
	if err != nil {
		return nil
	}
	rows := strings.Split(out, "\n")
	for len(rows) > 0 && strings.TrimRight(rows[len(rows)-1], " ") == "" {
		rows = rows[:len(rows)-1]
	}
	for i, r := range rows {
		rows[i] = strings.TrimRight(r, " ")
	}
	return rows
}

func historySize(s *tmuxtest.Server, pane string) int {
	n, _ := strconv.Atoi(s.Display(pane, "#{history_size}"))
	return n
}

// diffScrollback describes how the local pane's history and screen differ
// from the remote pane's, or returns "". With exact the two must hold the
// same rows. Without, the local pane may hold more or fewer old rows, and the
// rows both hold, counted from the newest, must be the same and at least
// atLeast. The text is compared first, with one tmux call a pane; the rows of
// the screen are compared with their attributes only once it is the same.
func (p *pair) diffScrollback(remotePane, localPane string, exact bool, atLeast int) string {
	r, l := fullText(p.remote, remotePane), fullText(p.local, localPane)
	rh, lh := historySize(p.remote, remotePane), historySize(p.local, localPane)
	var sb strings.Builder
	if exact && (len(r) != len(l) || rh != lh) {
		fmt.Fprintf(&sb, "remote has %d rows (%d of history), local %d (%d of history)\n", len(r), rh, len(l), lh)
	}
	n := min(len(r), len(l))
	if n < atLeast {
		fmt.Fprintf(&sb, "only %d rows to compare, want at least %d (remote %d, local %d)\n", n, atLeast, len(r), len(l))
	}
	shown := 0
	for i := 1; i <= n && shown < 5; i++ {
		if a, b := r[len(r)-i], l[len(l)-i]; a != b {
			fmt.Fprintf(&sb, "row %d from the end:\n remote %q\n local  %q\n", i, a, b)
			shown++
		}
	}
	if sb.Len() > 0 {
		return sb.String()
	}
	if d := diffPanes(p.remote, remotePane, p.local, localPane); d != "" {
		return "screen:\n" + d
	}
	return ""
}

func (p *pair) eventuallySameScrollback(remotePane, localPane string, exact bool, atLeast int) {
	p.t.Helper()
	var diff string
	// Polled gently: a dozen of these tests run at once, next to tests whose
	// timing is tighter.
	deadline := time.Now().Add(2 * tmuxtest.Timeout)
	for {
		if diff = p.diffScrollback(remotePane, localPane, exact, atLeast); diff == "" {
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	r, l := fullText(p.remote, remotePane), fullText(p.local, localPane)
	tail := func(rows []string) string { return strings.Join(rows[max(0, len(rows)-40):], "\n") }
	p.t.Fatalf("the local scrollback never matched the remote history:\n%s\nremote tail:\n%s\nlocal tail:\n%s",
		diff, tail(r), tail(l))
}

// styledHistory returns the newest n history rows of a pane with their escape
// sequences, each captured on its own.
func styledHistory(s *tmuxtest.Server, pane string, n int) []string {
	out := make([]string, 0, n)
	for y := -n; y < 0; y++ {
		row, err := s.TryRun("capture-pane", "-p", "-e", "-N", "-t", pane, "-S", strconv.Itoa(y), "-E", strconv.Itoa(y))
		if err != nil {
			return nil
		}
		out = append(out, row)
	}
	return tmuxtest.NormalizeRows(out)
}

var lineNumberRe = regexp.MustCompile(`^line (\d+)\b`)

// lineNumbers returns the numbers of the "line N" rows among rows.
func lineNumbers(rows []string) []int {
	var out []int
	for _, r := range rows {
		if m := lineNumberRe.FindStringSubmatch(r); m != nil {
			n, _ := strconv.Atoi(m[1])
			out = append(out, n)
		}
	}
	return out
}

// checkConsecutive fails unless nums counts up by one and ends at last.
func checkConsecutive(t *testing.T, nums []int, last int) {
	t.Helper()
	if len(nums) == 0 {
		t.Fatal("no numbered rows")
	}
	for i := 1; i < len(nums); i++ {
		if nums[i] != nums[i-1]+1 {
			t.Fatalf("rows are not consecutive: %d follows %d (at %d of %d)", nums[i], nums[i-1], i, len(nums))
		}
	}
	if got := nums[len(nums)-1]; got != last {
		t.Fatalf("the newest numbered row is %d, want %d", got, last)
	}
}

// emit is a shell snippet that prints rows "line FROM" to "line TO" in
// changing colours, pausing briefly after every PAUSE rows (0: never).
func emit(from, to, pause int) string {
	return emitThen(from, to, pause, "sleep 0.02")
}

// emitStepped is emit, except that after every STEP rows the snippet waits
// for a line of input instead of for the clock.
func emitStepped(from, to, step int) string {
	return emitThen(from, to, step, "read x")
}

func emitThen(from, to, every int, then string) string {
	s := fmt.Sprintf(`i=%d; while [ $i -le %d ]; do printf '\033[3%%dmline %%d\033[0m of \033[1mthe\033[0m output\n' $((i%%8)) $i; `, from, to)
	if every > 0 {
		s += fmt.Sprintf(`[ $((i%%%d)) -eq 0 ] && %s; `, every, then)
	}
	return s + `i=$((i+1)); done; `
}

func TestScrollbackBackfillAndFollow(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	// 200 rows are history before the viewer attaches; 300 more arrive while
	// it watches.
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		emit(1, 200, 0)+`printf 'READY\n'; read x; `+emit(201, 500, 7)+`printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "READY")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)

	p.eventuallySameScrollback(rp, v.pane, true, 200)
	if got := p.local.Display(v.pane, "#{alternate_on}"); got != "0" {
		t.Fatalf("the viewer is on the alternate screen (alternate_on=%s), which has no scrollback", got)
	}

	p.local.Run("send-keys", "-t", v.pane, "Enter")
	p.remote.WaitForText(rp, "DONE")
	p.eventuallySameScrollback(rp, v.pane, true, 500)
	checkConsecutive(t, lineNumbers(fullText(p.local, v.pane)), 500)

	// Colours and attributes are in the scrollback too, not just text.
	want, got := styledHistory(p.remote, rp, 40), styledHistory(p.local, v.pane, 40)
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("history row %d from the oldest of the last 40:\n remote %q\n local  %q", i, want[i], got)
		}
	}
	if !strings.Contains(strings.Join(got, ""), "\x1b[1m") {
		t.Fatalf("no attributes in the local history: %q", got[len(got)-1])
	}
}

func TestScrollbackAcrossHistoryTrims(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	// With a limit of 100 rows tmux drops the oldest 10 for every 10 that
	// arrive, which moves every row the viewer already has.
	p.remote.Run("set-option", "-g", "history-limit", "100")
	const step = 13
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		emit(1, 150, 0)+`printf 'READY\n'; read x; `+emitStepped(151, 900, step)+`printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "READY")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallySameScrollback(rp, v.pane, false, 100)

	p.local.Run("send-keys", "-t", v.pane, "Enter")
	// The rows come a step at a time, one or two trims each, and the next
	// step starts when the viewer shows the last one. So they arrive as fast
	// as this machine mirrors them: a slow machine cannot run out of time,
	// and a fast one cannot print more than the short history holds.
	for n := 151; n <= 900; n++ {
		if n%step == 0 {
			p.local.WaitForText(v.pane, fmt.Sprintf("line %d of", n))
			p.remote.Run("send-keys", "-t", rp, "Enter")
		}
	}
	p.remote.WaitForText(rp, "DONE")
	p.eventuallySameScrollback(rp, v.pane, false, 100)
	// The local pane keeps 2000 rows: it must hold every row since it
	// attached, each once, although the remote dropped most of them.
	nums := lineNumbers(fullText(p.local, v.pane))
	checkConsecutive(t, nums, 900)
	if len(nums) < 800 {
		t.Fatalf("the local scrollback holds %d numbered rows, want the 800 and more printed since the attach", len(nums))
	}
}

func TestScrollbackAfterBurst(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	// Far more rows than the history keeps, far faster than frames are sent.
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		`printf 'READY\n'; read x; seq 1 30000 | sed 's/^/line /'; printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "READY")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallyEqual(rp, v.pane)

	p.local.Run("send-keys", "-t", v.pane, "Enter")
	p.remote.WaitForText(rp, "DONE")
	p.eventuallySameScrollback(rp, v.pane, false, 1500)
	checkConsecutive(t, lineNumbers(fullText(p.local, v.pane)), 30000)
}

func TestScrollbackClearedWithTheRemoteHistory(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		emit(1, 120, 0)+`printf 'READY\n'; read x; printf '\033[2J\033[3J\033[H'; `+emit(121, 180, 0)+`printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "READY")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallySameScrollback(rp, v.pane, true, 120)

	p.local.Run("send-keys", "-t", v.pane, "Enter")
	p.remote.WaitForText(rp, "DONE")
	p.eventuallySameScrollback(rp, v.pane, true, 60)
	// Rows 1 to 120 were cleared on the remote, so they are gone here too.
	nums := lineNumbers(fullText(p.local, v.pane))
	checkConsecutive(t, nums, 180)
	if nums[0] != 121 {
		t.Fatalf("the local scrollback starts at line %d, want 121: the cleared rows are still there", nums[0])
	}
}

func TestScrollbackAndTheAlternateScreen(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		emit(1, 80, 0)+`printf 'READY\n'; read x; printf '\033[?1049h\033[2J\033[HFULLSCREEN\n'; read x; printf '\033[?1049l'; `+
			emit(81, 130, 0)+`printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "READY")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallySameScrollback(rp, v.pane, true, 80)

	// A full-screen program: the local pane goes to its alternate screen too,
	// and the scrollback stays as it is.
	p.local.Run("send-keys", "-t", v.pane, "Enter")
	p.remote.WaitForText(rp, "FULLSCREEN")
	p.eventuallyEqual(rp, v.pane)
	tmuxtest.Eventually(t, "the local pane to enter its alternate screen", func() bool {
		return p.local.Display(v.pane, "#{alternate_on}") == "1"
	})
	if rh, lh := historySize(p.remote, rp), historySize(p.local, v.pane); rh != lh {
		t.Fatalf("history changed while on the alternate screen: remote %d, local %d", rh, lh)
	}

	p.local.Run("send-keys", "-t", v.pane, "Enter")
	p.remote.WaitForText(rp, "DONE")
	p.eventuallySameScrollback(rp, v.pane, true, 130)
	if got := p.local.Display(v.pane, "#{alternate_on}"); got != "0" {
		t.Fatalf("alternate_on = %s after the program left the alternate screen", got)
	}
	checkConsecutive(t, lineNumbers(fullText(p.local, v.pane)), 130)
}

func TestScrollbackBackfillBehindAFullScreenProgram(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	// The viewer attaches while the program is on the alternate screen. The
	// history from before is still wanted.
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		emit(1, 90, 0)+`printf '\033[?1049h\033[2J\033[HFULLSCREEN\n'; read x; printf '\033[?1049l'; printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "FULLSCREEN")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallyEqual(rp, v.pane)
	tmuxtest.Eventually(t, "the history to arrive behind the alternate screen", func() bool {
		return historySize(p.local, v.pane) == historySize(p.remote, rp)
	})
	if got := p.local.Display(v.pane, "#{alternate_on}"); got != "1" {
		t.Fatalf("alternate_on = %s while the remote program is full screen", got)
	}

	p.local.Run("send-keys", "-t", v.pane, "Enter")
	p.remote.WaitForText(rp, "DONE")
	p.eventuallySameScrollback(rp, v.pane, true, 90)
}

func TestScrollbackAfterResize(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	// Rows longer than the pane, so that a new width reflows the history.
	long := strings.Repeat("word ", 30)
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		`i=1; while [ $i -le 60 ]; do printf 'line %d `+long+`\n' $i; i=$((i+1)); done; printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "DONE")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallySameScrollback(rp, v.pane, true, 60)

	p.local.Run("resize-window", "-t", v.pane, "-x", "72", "-y", "20")
	tmuxtest.Eventually(t, "the remote pane to follow the new size", func() bool {
		return paneSize(p.remote, rp) == "72x20"
	})
	p.eventuallySameScrollback(rp, v.pane, true, 60)

	p.local.Run("resize-window", "-t", v.pane, "-x", "120", "-y", "34")
	tmuxtest.Eventually(t, "the remote pane to follow the new size", func() bool {
		return paneSize(p.remote, rp) == "120x34"
	})
	p.eventuallySameScrollback(rp, v.pane, true, 60)
}

func TestScrollbackAfterReconnect(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp := p.remote.NewSession(uniq("main"), vw, vh,
		emit(1, 150, 0)+`printf 'READY\n'; read x; `+emit(151, 260, 0)+`printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "READY")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallySameScrollback(rp, v.pane, true, 150)

	// More output while the daemon is away.
	d.kill()
	p.remote.Run("send-keys", "-t", rp, "Enter")
	p.remote.WaitForText(rp, "DONE")
	d.restart()
	p.eventuallySameScrollback(rp, v.pane, true, 260)
	checkConsecutive(t, lineNumbers(fullText(p.local, v.pane)), 260)
}

func TestScrollbackKeepsWhatTheTerminalShowed(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp := p.remote.NewSession(uniq("main"), vw, vh, emit(1, 70, 0)+`printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "DONE")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewerAfter(d, rp, vw, vh, "echo BEFORE-ONE; echo BEFORE-TWO")
	p.eventuallySameScrollback(rp, v.pane, false, 70)
	rows := fullText(p.local, v.pane)
	if len(rows) < 2 || rows[0] != "BEFORE-ONE" || rows[1] != "BEFORE-TWO" {
		t.Fatalf("what the terminal showed before the viewer started is not at the top of its scrollback:\n%s",
			strings.Join(rows[:min(len(rows), 6)], "\n"))
	}
	if n := len(rows) - len(fullText(p.remote, rp)); n != 2 {
		t.Fatalf("the local pane holds %d rows more than the remote, want the 2 from before", n)
	}
}

func TestScrollbackOff(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp := p.remote.NewSession(uniq("main"), vw, vh, emit(1, 70, 0)+`printf 'DONE'; exec sleep 600`)
	p.remote.WaitForText(rp, "DONE")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh, "--scrollback", "0")
	p.eventuallyEqual(rp, v.pane)
	if got := p.local.Display(v.pane, "#{alternate_on} #{history_size}"); got != "1 0" {
		t.Fatalf("alternate_on and history_size = %s, want 1 0: without scrollback the viewer stays on the alternate screen", got)
	}
}
