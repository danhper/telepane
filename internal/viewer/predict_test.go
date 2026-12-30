package viewer

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/frame"
	"github.com/danhper/telepane/internal/wire"
)

func TestParsePredictEdits(t *testing.T) {
	keys, ok := parsePredictEdits([]byte("a日\x7f\x08\x1b[D\x1bOC"))
	if !ok || len(keys) != 6 {
		t.Fatalf("parsePredictEdits = %+v, %v", keys, ok)
	}
	if keys[0].kind != editChar || keys[0].r != 'a' || keys[0].width != 1 {
		t.Fatalf("key 0 = %+v", keys[0])
	}
	if keys[1].kind != editChar || keys[1].r != '日' || keys[1].width != 2 {
		t.Fatalf("key 1 = %+v", keys[1])
	}
	if keys[2].kind != editBackspace || keys[3].kind != editBackspace {
		t.Fatalf("backspaces = %+v, %+v", keys[2], keys[3])
	}
	if keys[4].kind != editLeft || keys[5].kind != editRight {
		t.Fatalf("arrows = %+v, %+v", keys[4], keys[5])
	}

	for _, bad := range [][]byte{
		[]byte("\r"),
		[]byte("\n"),
		[]byte("\t"),
		[]byte("\x03"),
		[]byte("\x1b"),
		[]byte("\x1b[A"),
		[]byte("\x1b[<0;1;1M"),
		[]byte("e\u0301"),
		{0xff},
		[]byte(strings.Repeat("a", maxPredictChunk+1)),
	} {
		if _, ok := parsePredictEdits(bad); ok {
			t.Errorf("parsePredictEdits(%q) = ok, want false", bad)
		}
	}
}

func TestPredictorAlwaysEditsAndBorders(t *testing.T) {
	fast(t)
	predictUnderlineDelay = 100 * time.Millisecond

	t0 := time.Unix(1000, 0)
	p := newPredictor(PredictAlways)

	// Boxed TUI input line with shaded background.
	base := &frame.State{
		Cols: 14, Rows: 2,
		Lines:  [][]byte{[]byte("│ \x1b[48;5;236mhi     \x1b[0m│"), nil},
		Cursor: wire.Cursor{X: 4, Y: 0, Visible: true},
	}
	p.onFrame(base, 0, true, t0)

	// Type '!' mid-box: shifts blank spaces right without touching '│'.
	if !p.onInput(1, []byte("!"), base, t0) {
		t.Fatal("PredictAlways did not mark dirty on input")
	}
	got := p.Apply(base, t0)
	if got.Cursor.X != 5 {
		t.Fatalf("cursor X = %d, want 5", got.Cursor.X)
	}
	cells := frame.RowCells(got.Lines[0], 14)
	if cells[4].Text != "!" || cells[4].SGR != "\x1b[48;5;236m" || cells[9].Text != "│" {
		t.Fatalf("cells after insert: col4=%+v col9=%+v", cells[4], cells[9])
	}

	// After predictUnderlineDelay, predicted char is underlined.
	gotUnder := p.Apply(base, t0.Add(predictUnderlineDelay))
	cellsUnder := frame.RowCells(gotUnder.Lines[0], 14)
	if !strings.Contains(cellsUnder[4].SGR, "\x1b[4m") {
		t.Fatalf("expected underline SGR, got %q", cellsUnder[4].SGR)
	}

	// Left arrow + insert + Backspace keep the border intact.
	p.onInput(2, []byte("\x1b[D"), base, t0.Add(10*time.Millisecond))
	p.onInput(3, []byte("X"), base, t0.Add(20*time.Millisecond))
	p.onInput(4, []byte("\x7f"), base, t0.Add(30*time.Millisecond))
	got2 := p.Apply(base, t0.Add(30*time.Millisecond))
	if got2.Cursor.X != 4 {
		t.Fatalf("cursor X after left/X/BS = %d, want 4", got2.Cursor.X)
	}
	cells2 := frame.RowCells(got2.Lines[0], 14)
	if cells2[4].Text != "!" || cells2[9].Text != "│" {
		t.Fatalf("cells after left/X/BS: col4=%+v col9=%+v", cells2[4], cells2[9])
	}
}

func TestPredictorWideMidLineInsertAndBackspace(t *testing.T) {
	fast(t)
	t0 := time.Unix(1000, 0)
	p := newPredictor(PredictAlways)
	base := &frame.State{
		Cols: 12, Rows: 1,
		Lines:  [][]byte{[]byte("$ 日本")},
		Cursor: wire.Cursor{X: 2, Y: 0, Visible: true},
	}
	p.onFrame(base, 0, true, t0)
	p.onInput(1, []byte("a"), base, t0)
	got := p.Apply(base, t0)
	if string(got.Lines[0]) != "$ a日本" || got.Cursor.X != 3 {
		t.Fatalf("after insert before wide char: %q X=%d", got.Lines[0], got.Cursor.X)
	}
	p.onInput(2, []byte("語"), base, t0.Add(time.Millisecond))
	got = p.Apply(base, t0.Add(time.Millisecond))
	if string(got.Lines[0]) != "$ a語日本" || got.Cursor.X != 5 {
		t.Fatalf("after wide insert: %q X=%d", got.Lines[0], got.Cursor.X)
	}
	p.onInput(3, []byte("\x7f"), base, t0.Add(2*time.Millisecond))
	got = p.Apply(base, t0.Add(2*time.Millisecond))
	if string(got.Lines[0]) != "$ a日本" || got.Cursor.X != 3 {
		t.Fatalf("after wide backspace: %q X=%d", got.Lines[0], got.Cursor.X)
	}
}

func TestPredictorAdaptiveVerificationAndPasswordSafety(t *testing.T) {
	fast(t)
	predictRTTThreshold = 30 * time.Millisecond
	predictShowDelay = 50 * time.Millisecond
	predictGraceWindow = 100 * time.Millisecond

	t0 := time.Unix(1000, 0)
	p := newPredictor(PredictAdaptive)
	prompt := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("Password: "), nil},
		Cursor: wire.Cursor{X: 10, Y: 0, Visible: true},
	}
	p.onFrame(prompt, 0, true, t0)

	// Typing at a password prompt: tentative epoch never displays, and
	// typing + Backspace on an unchanged screen must never verify the epoch.
	p.onInput(1, []byte("s"), prompt, t0)
	p.onInput(2, []byte("\x7f"), prompt, t0.Add(10*time.Millisecond))
	if p.shouldShow(t0.Add(200 * time.Millisecond)) {
		t.Fatal("tentative password prediction was shown")
	}
	p.onFrame(prompt, 2, false, t0.Add(20*time.Millisecond))
	if p.verifiedEpoch() {
		t.Fatal("unchanged password prompt verified epoch via char+backspace")
	}

	// Typing another secret char and getting a Pong triggers grace-window expiry.
	p.onInput(3, []byte("x"), prompt, t0.Add(30*time.Millisecond))
	p.onPong(3, t0.Add(40*time.Millisecond))
	p.onTick(t0.Add(150 * time.Millisecond))
	if len(p.preds) != 0 {
		t.Fatalf("silent password prediction did not expire: %+v", p.preds)
	}

	// Normal prompt: 2 fast echoes verify the epoch without displaying yet.
	sh := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("$ "), nil},
		Cursor: wire.Cursor{X: 2, Y: 0, Visible: true},
	}
	p.onFrame(sh, 3, false, t0.Add(200*time.Millisecond))
	p.onInput(4, []byte("h"), sh, t0.Add(210*time.Millisecond))
	sh1 := &frame.State{Cols: 20, Rows: 2, Lines: [][]byte{[]byte("$ h"), nil}, Cursor: wire.Cursor{X: 3, Y: 0, Visible: true}}
	p.onFrame(sh1, 4, false, t0.Add(215*time.Millisecond))
	p.onInput(5, []byte("i"), sh1, t0.Add(220*time.Millisecond))
	sh2 := &frame.State{Cols: 20, Rows: 2, Lines: [][]byte{[]byte("$ hi"), nil}, Cursor: wire.Cursor{X: 4, Y: 0, Visible: true}}
	p.onFrame(sh2, 5, false, t0.Add(225*time.Millisecond))
	if !p.verifiedEpoch() {
		t.Fatal("epoch not verified after two confirmed echoes")
	}

	// Next char stays hidden before predictShowDelay on a fast link, then
	// reveals once stalled past predictShowDelay.
	p.onInput(6, []byte("!"), sh2, t0.Add(300*time.Millisecond))
	if p.shouldShow(t0.Add(310 * time.Millisecond)) {
		t.Fatal("fast link showed prediction before predictShowDelay")
	}
	if !p.onTick(t0.Add(350*time.Millisecond)) || !p.shouldShow(t0.Add(350*time.Millisecond)) {
		t.Fatal("stalled prediction did not reveal at predictShowDelay")
	}
	// Confirming a trailing space works even though tmux omits trailing spaces.
	sh3 := &frame.State{Cols: 20, Rows: 2, Lines: [][]byte{[]byte("$ hi!"), nil}, Cursor: wire.Cursor{X: 5, Y: 0, Visible: true}}
	p.onFrame(sh3, 6, false, t0.Add(400*time.Millisecond))
	p.onInput(7, []byte(" "), sh3, t0.Add(410*time.Millisecond))
	sh4 := &frame.State{Cols: 20, Rows: 2, Lines: [][]byte{[]byte("$ hi!"), nil}, Cursor: wire.Cursor{X: 6, Y: 0, Visible: true}}
	p.onFrame(sh4, 7, false, t0.Add(420*time.Millisecond))
	if len(p.preds) != 0 || !p.verifiedEpoch() {
		t.Fatalf("trailing space confirmation failed: preds=%+v verified=%v", p.preds, p.verifiedEpoch())
	}
}

func TestPredictorBatchAndGraceWindow(t *testing.T) {
	fast(t)
	predictGraceWindow = 100 * time.Millisecond

	t0 := time.Unix(1000, 0)
	p := newPredictor(PredictAlways)
	s0 := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("stream 0"), []byte("$ ")},
		Cursor: wire.Cursor{X: 2, Y: 1, Visible: true},
	}
	p.onFrame(s0, 0, true, t0)

	// Type 'a', Backspace, 'b' before any echo arrives.
	p.onInput(1, []byte("a"), s0, t0)
	p.onInput(2, []byte("\x7f"), s0, t0.Add(5*time.Millisecond))
	p.onInput(3, []byte("b"), s0, t0.Add(10*time.Millisecond))

	// A streaming frame with InputSeq=3 arrives before the remote app echoed
	// row 1: grace window keeps predictions alive.
	sStream := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("stream 1"), []byte("$ ")},
		Cursor: wire.Cursor{X: 2, Y: 1, Visible: true},
	}
	p.onFrame(sStream, 3, false, t0.Add(20*time.Millisecond))
	if len(p.preds) != 3 {
		t.Fatalf("streaming frame prematurely killed predictions: len=%d", len(p.preds))
	}

	// Authoritative echo arrives within grace window with final result "$ b":
	// batch prefix simulation confirms all 3 edits cleanly.
	sFinal := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("stream 1"), []byte("$ b")},
		Cursor: wire.Cursor{X: 3, Y: 1, Visible: true},
	}
	p.onFrame(sFinal, 3, false, t0.Add(50*time.Millisecond))
	if len(p.preds) != 0 {
		t.Fatalf("batch echo left unconfirmed predictions: %+v", p.preds)
	}

	// Now test grace-window expiry on a genuine mismatch (e.g. silent key).
	p.onInput(4, []byte("z"), sFinal, t0.Add(60*time.Millisecond))
	p.onFrame(sFinal, 4, false, t0.Add(70*time.Millisecond))
	if len(p.preds) != 1 {
		t.Fatal("prediction dropped before grace window")
	}
	p.onTick(t0.Add(180 * time.Millisecond))
	if len(p.preds) != 0 {
		t.Fatalf("prediction survived past grace window: %+v", p.preds)
	}
}

func TestPredictorHiddenCursorAndVimMismatch(t *testing.T) {
	fast(t)
	t0 := time.Unix(1000, 0)
	p := newPredictor(PredictAlways)

	// Hidden cursor disables prediction.
	hidden := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("fake cursor TUI"), nil},
		Cursor: wire.Cursor{X: 0, Y: 0, Visible: false},
	}
	p.onFrame(hidden, 0, true, t0)
	p.onInput(1, []byte("a"), hidden, t0)
	if len(p.preds) != 0 {
		t.Fatal("predicted while cursor was hidden")
	}

	// Vim normal mode: 'j' moves cursor down instead of echoing 'j' -> instant kill.
	vim0 := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("line 1"), []byte("line 2")},
		Cursor: wire.Cursor{X: 0, Y: 0, Visible: true},
		Modes:  wire.Modes{Alt: true},
	}
	p.onFrame(vim0, 1, false, t0.Add(10*time.Millisecond))
	p.onInput(2, []byte("j"), vim0, t0.Add(20*time.Millisecond))
	vim1 := &frame.State{
		Cols: 20, Rows: 2,
		Lines:  [][]byte{[]byte("line 1"), []byte("line 2")},
		Cursor: wire.Cursor{X: 0, Y: 1, Visible: true},
		Modes:  wire.Modes{Alt: true},
	}
	p.onFrame(vim1, 2, false, t0.Add(30*time.Millisecond))
	if len(p.preds) != 0 || p.verifiedEpoch() {
		t.Fatalf("vim normal move did not kill epoch: preds=%+v verified=%v", p.preds, p.verifiedEpoch())
	}
}

func TestViewerPredictAdaptiveStallUnderlineAndConfirm(t *testing.T) {
	h := startTuned(t, func() {
		predictRTTThreshold = 200 * time.Millisecond
		predictShowDelay = 25 * time.Millisecond
		predictUnderlineDelay = 60 * time.Millisecond
		predictShowWindow = 5 * time.Second
	}, func(o *Options) { o.Predict = PredictAdaptive })
	c := h.d.accept(t)

	s0 := mkState(40, 10, "$ ")
	s0.Cursor = wire.Cursor{X: 2, Y: 0, Visible: true}
	c.send(t, frameFor(nil, s0, 1))
	next[*wire.Ack](t, c)

	// Confirm two fast echoes to verify the epoch.
	h.term.type_(t, "a")
	next[*wire.Input](t, c)
	s1 := mkState(40, 10, "$ a")
	s1.Cursor = wire.Cursor{X: 3, Y: 0, Visible: true}
	f2 := frameFor(s0, s1, 2)
	f2.InputSeq = 1
	c.send(t, f2)
	next[*wire.Ack](t, c)

	h.term.type_(t, "b")
	next[*wire.Input](t, c)
	s2 := mkState(40, 10, "$ ab")
	s2.Cursor = wire.Cursor{X: 4, Y: 0, Visible: true}
	f3 := frameFor(s1, s2, 3)
	f3.InputSeq = 2
	c.send(t, f3)
	next[*wire.Ack](t, c)

	// Now stall 'c': it should appear after predictShowDelay, then underline
	// after predictUnderlineDelay.
	h.term.type_(t, "c")
	next[*wire.Input](t, c)
	h.waitOutputContains("$ abc")
	h.waitOutputContains("\x1b[4mc\x1b[0m")

	// Authoritative frame confirms 'c' and removes the underline.
	before := len(h.term.output())
	s3 := mkState(40, 10, "$ abc")
	s3.Cursor = wire.Cursor{X: 5, Y: 0, Visible: true}
	f4 := frameFor(s2, s3, 4)
	f4.InputSeq = 3
	c.send(t, f4)
	next[*wire.Ack](t, c)
	eventually(t, "confirmed non-underlined row painted", func() bool {
		tail := h.term.output()[before:]
		return bytes.Contains(tail, []byte("$ abc")) && !bytes.Contains(tail, []byte("\x1b[4mc"))
	})
}

func TestViewerPredictPasswordNeverDisplayed(t *testing.T) {
	h := startTuned(t, func() {
		lagProbeDelay = 15 * time.Millisecond
		predictShowDelay = 10 * time.Millisecond
		predictGraceWindow = 20 * time.Millisecond
	}, func(o *Options) { o.Predict = PredictAdaptive })
	c := h.d.accept(t)

	s0 := mkState(40, 10, "Password: ")
	s0.Cursor = wire.Cursor{X: 10, Y: 0, Visible: true}
	c.send(t, frameFor(nil, s0, 1))
	next[*wire.Ack](t, c)

	h.term.type_(t, "s")
	next[*wire.Input](t, c)
	p := next[*wire.Ping](t, c)
	c.send(t, &wire.Pong{T: p.T})
	eventually(t, "pong processed", func() bool { return h.logs.count("round trip") == 1 })

	time.Sleep(50 * time.Millisecond)
	if bytes.Contains(h.term.output(), []byte("Password: s")) {
		t.Fatal("password character was locally echoed")
	}
}

func TestViewerPredictResetsOnDisconnectAndPaste(t *testing.T) {
	h := startTuned(t, func() {
		predictUnderlineDelay = time.Hour
	}, func(o *Options) { o.Predict = PredictAlways })
	c := h.d.accept(t)

	s0 := mkState(40, 10, "$ ")
	s0.Cursor = wire.Cursor{X: 2, Y: 0, Visible: true}
	s0.Modes = wire.Modes{Private: []int{2004}}
	c.send(t, frameFor(nil, s0, 1))
	next[*wire.Ack](t, c)

	// Split bracketed paste must not locally echo its interior chunk.
	before := len(h.term.output())
	h.term.type_(t, "\x1b[200~")
	next[*wire.Input](t, c)
	h.term.type_(t, "pasted")
	next[*wire.Input](t, c)
	h.term.type_(t, "\x1b[201~")
	next[*wire.Input](t, c)
	if bytes.Contains(h.term.output()[before:], []byte("pasted")) {
		t.Fatal("bracketed paste text was locally echoed")
	}

	// Prediction active before disconnect is cleared cleanly on reconnect.
	h.term.type_(t, "z")
	next[*wire.Input](t, c)
	h.waitOutputContains("$ z")

	h.block(c)
	h.blocked.Store(false)
	c2 := h.d.accept(t)
	before2 := len(h.term.output())
	sFresh := mkState(40, 10, "$ ")
	sFresh.Cursor = wire.Cursor{X: 2, Y: 0, Visible: true}
	c2.send(t, frameFor(nil, sFresh, 1))
	next[*wire.Ack](t, c2)
	if bytes.Contains(h.term.output()[before2:], []byte("$ z")) {
		t.Fatal("stale prediction survived disconnect")
	}
}
