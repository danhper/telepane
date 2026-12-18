package history

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// replayEnv makes the test binary act as the program a target pane runs: it
// replays the named file onto its stdout, a real pty, which is what the
// teleport wrapper does.
const replayEnv = "TELEPANE_HISTORY_REPLAY"

func TestMain(m *testing.M) {
	if file := os.Getenv(replayEnv); file != "" {
		data, err := os.ReadFile(file)
		if err == nil {
			err = Replay(os.Stdout, data)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

var counter atomic.Int32

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// source starts a pane of the given size running script, which must end by
// printing END without a newline, and returns its id once END shows.
func source(t *testing.T, srv *tmuxtest.Server, cols, rows int, script string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "src.sh")
	if err := os.WriteFile(file, []byte(script+"\nprintf END\nexec sleep 600\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pane := srv.NewSession("src"+strconv.Itoa(int(counter.Add(1))), cols, rows, "sh "+shQuote(file))
	srv.WaitForText(pane, "END")
	return pane
}

// replayInto replays data into a new pane of the given size, where Replay
// itself runs, followed by tail (shell commands), and waits for DONE.
func replayInto(t *testing.T, srv *tmuxtest.Server, data []byte, cols, rows int, tail string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := replayEnv + "=" + shQuote(file) + " " + shQuote(exe) + "; " + tail + "printf DONE; exec sleep 600"
	pane := srv.NewSession("dst"+strconv.Itoa(int(counter.Add(1))), cols, rows, cmd)
	srv.WaitForText(pane, "DONE")
	return pane
}

func capture(t *testing.T, srv *tmuxtest.Server, pane string, max int) []byte {
	t.Helper()
	got, err := Capture(context.Background(), srv.Target, pane, max)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// above counts the rows above the pane's cursor, history included.
func above(srv *tmuxtest.Server, pane string) int {
	f := strings.Fields(srv.Display(pane, "#{cursor_y} #{history_size}"))
	y, _ := strconv.Atoi(f[0])
	h, _ := strconv.Atoi(f[1])
	return y + h
}

// aboveText is the text above the cursor, joined lines when join is set, with
// trailing blanks removed.
func aboveText(srv *tmuxtest.Server, pane string, join bool) []string {
	args := []string{"capture-pane", "-p", "-t", pane, "-S", "-", "-E", "#{e|-:#{cursor_y},1}"}
	if join {
		args = append(args, "-J")
	}
	n := above(srv, pane)
	if n == 0 {
		return nil
	}
	lines := strings.Split(srv.Run(args...), "\n")
	// With the cursor on row 0 the end is -1: the last history row.
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return lines
}

// rowEsc captures the row with the given index, counted from the oldest
// history row, with escape sequences, from default attributes.
func rowEsc(srv *tmuxtest.Server, pane string, idx int) string {
	at := fmt.Sprintf("#{e|-:%d,#{history_size}}", idx)
	return tmuxtest.Normalize(srv.Run("capture-pane", "-p", "-e", "-t", pane, "-S", at, "-E", at))
}

func TestCaptureRejectsBadPane(t *testing.T) {
	for _, p := range []string{"", "1", "%", "%1;kill-server", "%1 ", "main", "%a"} {
		if _, err := Capture(context.Background(), tmuxctl.Target{}, p, 100); err == nil {
			t.Errorf("pane %q accepted", p)
		}
	}
}

func TestNormalize(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain trailing blanks", "abc   \nd\n", "abc\nd\n"},
		{"blank line", "a\n   \nb\n", "a\n\nb\n"},
		{"background blanks kept", "x\x1b[41m  \x1b[0m\n", "x\x1b[41m  \x1b[0m\n"},
		{"blanks after reset", "x\x1b[41m  \x1b[0m   \n", "x\x1b[41m  \x1b[0m\n"},
		{"foreground blanks go", "\x1b[31mx  \n", "\x1b[31mx\x1b[0m\n"},
		{"state carries to next line", "\x1b[31;1mx\ny\n", "\x1b[31;1mx\x1b[0m\n\x1b[0;1;31my\x1b[0m\n"},
		{"link", "\x1b]8;;http://x\x1b\\a\nb\x1b]8;;\x1b\\\n",
			"\x1b]8;;http://x\x1b\\a\x1b]8;;\x1b\\\n\x1b]8;;http://x\x1b\\b\x1b]8;;\x1b\\\n"},
		{"overline 5:3 becomes 53", "\x1b[1;5:3mx\x1b[0m\n", "\x1b[1;53mx\x1b[0m\n"},
		{"overline alone, then carried", "\x1b[5:3mx\ny\n", "\x1b[53mx\x1b[0m\n\x1b[0;53my\x1b[0m\n"},
		{"colour sub-parameters untouched", "\x1b[38:5:3mx\x1b[0m 5:3\n", "\x1b[38:5:3mx\x1b[0m 5:3\n"},
	}
	for _, c := range cases {
		if got := string(normalize([]byte(c.in), 1<<20)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	got := normalize([]byte("aaaa\nbbbb\ncccc\n"), 10)
	if string(got) != "bbbb\ncccc\n" {
		t.Errorf("max cut: got %q", got)
	}
	if got := normalize([]byte("aaaa\n"), 3); len(got) != 0 {
		t.Errorf("a line over the limit must be dropped, got %q", got)
	}
}

const coloured = `
i=1
while [ $i -le 300 ]; do
  c=$((31 + i % 7))
  printf '\033[%dm%03d line \033[1;4mbold\033[0m \033[38;2;10;200;30mrgb\033[0m \033[44;97mbg\033[0m \033[3;9mit\033[0m\n' $c $i
  case $i in
    150) printf '\033[32mleft open\n' ;;
    151) printf 'still green\033[0m\n' ;;
  esac
  i=$((i+1))
done
`

func TestRoundTripSameWidth(t *testing.T) {
	srv := tmuxtest.Start(t)
	src := source(t, srv, 80, 24, coloured)
	data := capture(t, srv, src, 1<<20)
	n := above(srv, src)
	if n < 300 {
		t.Fatalf("source has only %d rows above its cursor", n)
	}
	dst := replayInto(t, srv, data, 80, 24, "")

	if got := above(srv, dst); got != n {
		t.Fatalf("target has %d rows above the cursor, source %d", got, n)
	}
	want, got := aboveText(srv, src, false), aboveText(srv, dst, false)
	if strings.Join(want, "\n") != strings.Join(got, "\n") {
		t.Fatalf("text differs:\nsource tail %q\ntarget tail %q", want[len(want)-3:], got[len(got)-3:])
	}
	if strings.Contains(strings.Join(got, "\n"), "END") || strings.Contains(strings.Join(got, "\n"), "DONE") {
		t.Fatal("the cursor row leaked into the capture")
	}
	for i := 0; i < n; i += 7 {
		if w, g := rowEsc(srv, src, i), rowEsc(srv, dst, i); w != g {
			t.Fatalf("row %d differs:\nsource %q\ntarget %q", i, w, g)
		}
	}
	// The row after the one that leaves a colour open, and the open one.
	for _, i := range []int{n - 150, n - 149, n - 148} {
		if w, g := rowEsc(srv, src, i), rowEsc(srv, dst, i); w != g {
			t.Fatalf("row %d differs:\nsource %q\ntarget %q", i, w, g)
		}
	}
	if !strings.Contains(rowEsc(srv, dst, 5), "\x1b[") {
		t.Fatal("colours were lost")
	}
}

func TestOtherWidths(t *testing.T) {
	srv := tmuxtest.Start(t)
	src := source(t, srv, 80, 24, coloured)
	data := capture(t, srv, src, 1<<20)
	want := aboveText(srv, src, true)
	for _, w := range []int{40, 120} {
		dst := replayInto(t, srv, data, w, 24, "")
		got := aboveText(srv, dst, true)
		if strings.Join(want, "\n") != strings.Join(got, "\n") {
			t.Errorf("width %d: logical lines differ (%d vs %d lines)", w, len(want), len(got))
		}
	}
}

const special = `
seq 1 30
n=0; while [ $n -lt 8 ]; do printf '0123456789'; n=$((n+1)); done; printf '\n'
n=0; while [ $n -lt 20 ]; do printf '0123456789'; n=$((n+1)); done; printf '\n'
n=0; while [ $n -lt 79 ]; do printf 'a'; n=$((n+1)); done; printf '好好b\n'
n=0; while [ $n -lt 45 ]; do printf '好'; n=$((n+1)); done; printf '\n'
n=0; while [ $n -lt 45 ]; do printf '😀'; n=$((n+1)); done; printf 'z\n'
printf 'a\tb\tc\n'
printf '\n\n'
printf '    \n'
printf '\033[41m   \033[0m|\033[7m  \033[0m|\n'
printf 'tail\n'
`

func TestSpecialLines(t *testing.T) {
	srv := tmuxtest.Start(t)
	src := source(t, srv, 80, 24, special)
	data := capture(t, srv, src, 1<<20)
	n := above(srv, src)
	for _, w := range []int{80, 40, 120} {
		dst := replayInto(t, srv, data, w, 24, "")
		if w == 80 {
			if got := above(srv, dst); got != n {
				t.Fatalf("rows above the cursor: %d, want %d", got, n)
			}
			a, b := aboveText(srv, src, false), aboveText(srv, dst, false)
			if strings.Join(a, "\n") != strings.Join(b, "\n") {
				t.Fatalf("rows differ at the same width:\n%q\n%q", a[len(a)-14:], b[len(b)-14:])
			}
			for i := n - 14; i < n; i++ {
				if a, b := rowEsc(srv, src, i), rowEsc(srv, dst, i); a != b {
					t.Fatalf("row %d differs: %q vs %q", i, a, b)
				}
			}
		}
		a, b := aboveText(srv, src, true), aboveText(srv, dst, true)
		if strings.Join(a, "\n") != strings.Join(b, "\n") {
			t.Errorf("width %d: logical lines differ:\n%q\n%q", w, a[len(a)-14:], b[len(b)-14:])
		}
	}
}

func TestTrailingSpacesDoNotWrap(t *testing.T) {
	srv := tmuxtest.Start(t)
	// What zsh does before a prompt: a "%" and a row of spaces, then a carriage
	// return and the prompt over them.
	src := source(t, srv, 80, 24, `
n=0
while [ $n -lt 6 ]; do
  printf '%%%79s\r$ prompt %d\n' '' $n
  n=$((n+1))
done`)
	data := capture(t, srv, src, 1<<20)
	if bytes.Contains(data, []byte("  \n")) {
		t.Fatalf("trailing blanks kept: %q", data)
	}
	dst := replayInto(t, srv, data, 40, 24, "")
	if got, want := above(srv, dst), above(srv, src); got != want {
		t.Fatalf("target has %d rows above the cursor, want %d: blank rows were added", got, want)
	}
	if a, b := aboveText(srv, src, true), aboveText(srv, dst, true); strings.Join(a, "\n") != strings.Join(b, "\n") {
		t.Fatalf("logical lines differ:\n%q\n%q", a, b)
	}
}

func TestMaxBytes(t *testing.T) {
	srv := tmuxtest.Start(t)
	// The colour changes every tenth line, so the lines in between depend on
	// the state of the lines before them.
	src := source(t, srv, 80, 24, `
i=1
while [ $i -le 300 ]; do
  if [ $((i % 10)) -eq 0 ]; then printf '\033[%dm\033[1m' $((31 + i / 10 % 6)); fi
  printf 'line %03d with some text\n' $i
  i=$((i+1))
done`)
	full := capture(t, srv, src, 1<<20)
	limit := len(full) / 3
	got := capture(t, srv, src, limit)
	if len(got) == 0 || len(got) > limit {
		t.Fatalf("got %d bytes for a limit of %d", len(got), limit)
	}
	if !bytes.HasSuffix(full, got) {
		t.Fatal("the cut result is not the newest part of the full one")
	}
	if got[len(got)-1] != '\n' || full[len(full)-len(got)-1] != '\n' {
		t.Fatal("not cut at a line boundary")
	}
	if !bytes.Contains(got, []byte("line 299 ")) {
		t.Fatal("newest line missing")
	}
	if len(capture(t, srv, src, 5)) != 0 {
		t.Fatal("a limit smaller than a line must give nothing")
	}

	dst := replayInto(t, srv, got, 80, 24, "")
	k, n := above(srv, dst), above(srv, src)
	if k < 20 {
		t.Fatalf("only %d rows kept", k)
	}
	for j := 0; j < k; j++ {
		if a, b := rowEsc(srv, src, n-k+j), rowEsc(srv, dst, j); a != b {
			t.Fatalf("kept row %d differs: %q vs %q", j, a, b)
		}
	}
}

func TestAlternateScreen(t *testing.T) {
	srv := tmuxtest.Start(t)
	src := source(t, srv, 80, 24, `seq 1 40; printf '\033[?1049hALTONE\nALTTWO\n'`)
	if srv.Display(src, "#{alternate_on}") != "1" {
		t.Fatal("pane is not on its alternate screen")
	}
	hist, _ := strconv.Atoi(srv.Display(src, "#{history_size}"))
	got := string(capture(t, srv, src, 1<<20))
	if strings.Contains(got, "ALT") {
		t.Fatalf("alternate screen content captured: %q", got)
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != hist || lines[0] != "1" || lines[len(lines)-1] != strconv.Itoa(hist) {
		t.Fatalf("want the %d history rows 1..%d, got %q", hist, hist, lines)
	}
}

func TestEmptyPane(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewSession("empty", 80, 24, "exec sleep 600")
	if got := capture(t, srv, pane, 1<<20); len(got) != 0 {
		t.Fatalf("got %q", got)
	}
	var buf bytes.Buffer
	if err := Replay(&buf, nil); err != nil || buf.Len() != 0 {
		t.Fatalf("Replay(nil) wrote %q, err %v", buf.Bytes(), err)
	}
	dst := replayInto(t, srv, nil, 80, 24, "")
	if got := srv.Display(dst, "#{cursor_y} #{history_size}"); got != "0 0" {
		t.Fatalf("cursor and history after an empty replay: %q", got)
	}
}

func TestBlankRowsOnlyAreNotEmpty(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewSession("blank", 80, 24, "printf '\\n\\nEND'; exec sleep 600")
	srv.WaitForText(pane, "END")
	if got := capture(t, srv, pane, 1<<20); string(got) != "\n\n" {
		t.Fatalf("got %q", got)
	}
}

func TestReplayLeavesCleanTerminal(t *testing.T) {
	srv := tmuxtest.Start(t)
	for name, data := range map[string]string{
		"colour": "first\n\x1b[31;44mred text",
		"link":   "first\n\x1b[1m\x1b]8;;http://example.com\x1b\\linked",
	} {
		dst := replayInto(t, srv, []byte(data), 80, 24, "printf 'X\\n'; ")
		if got := srv.Run("display-message", "-p", "-t", dst, "#{cursor_y}"); got != "3" {
			t.Errorf("%s: cursor row %s, want 3 (X on row 2, DONE after it)", name, got)
		}
		row := srv.Run("capture-pane", "-p", "-e", "-t", dst, "-S", "2", "-E", "2")
		if strings.Contains(row, "\x1b") {
			t.Errorf("%s: next line has attributes: %q", name, row)
		}
		if !strings.HasPrefix(row, "X") {
			t.Errorf("%s: next line does not start at column 0: %q", name, row)
		}
	}
}

func TestOverlineRoundTrip(t *testing.T) {
	srv := tmuxtest.Start(t)
	src := source(t, srv, 80, 24, `
printf 'plain\n'
printf '\033[53mover\033[0m after\n'
printf '\033[53mstays open\n'
printf 'carried\033[0m\n'
printf 'done\n'
`)
	data := capture(t, srv, src, 1<<20)
	if strings.Contains(string(data), "5:3") {
		t.Fatalf("raw 5:3 left in %q", data)
	}
	n := above(srv, src)
	dst := replayInto(t, srv, data, 80, 24, "")
	if got := above(srv, dst); got != n {
		t.Fatalf("rows above the cursor: %d, want %d", got, n)
	}
	for i := n - 5; i < n; i++ {
		w, g := rowEsc(srv, src, i), rowEsc(srv, dst, i)
		if w != g {
			t.Errorf("row %d differs:\nsource %q\ntarget %q", i, w, g)
		}
	}
	if !strings.Contains(rowEsc(srv, dst, n-4), "5:3") {
		t.Errorf("overline lost: %q", rowEsc(srv, dst, n-4))
	}
}
