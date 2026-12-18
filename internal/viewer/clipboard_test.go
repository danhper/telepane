package viewer

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// fakeSink is a TextSink that records what it was given.
type fakeSink struct {
	mu    sync.Mutex
	texts []string
}

func (f *fakeSink) SetText(_ context.Context, text []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, string(text))
	return nil
}

func (f *fakeSink) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.texts)
}

func TestClipboardAndBell(t *testing.T) {
	sink := &fakeSink{}
	h := start(t, func(o *Options) { o.Copy = sink; o.CopyOSC52 = true; o.ReadOnly = true })
	c := h.d.accept(t)
	c.send(t, frameFor(nil, mkState(40, 10, "x"), 1))
	c.send(t, &wire.Event{Kind: wire.EventClipboard, Data: []byte("copied text")})
	c.send(t, &wire.Event{Kind: wire.EventBell})
	eventually(t, "the clipboard to be set", func() bool { return slices.Equal(sink.got(), []string{"copied text"}) })
	h.waitOutputContains("\x1b]52;c;Y29waWVkIHRleHQ=\x07")
	// The bell, besides the BEL that ends the OSC 52.
	eventually(t, "the bell", func() bool { return bytes.Count(h.term.output(), []byte{7}) == 2 })
}

// A copier that is slow only ever has the latest text waiting.
func TestCopierLatestWins(t *testing.T) {
	block := make(chan struct{})
	var mu sync.Mutex
	var got []string
	sink := sinkFunc(func(_ context.Context, text []byte) error {
		<-block
		mu.Lock()
		got = append(got, string(text))
		mu.Unlock()
		return nil
	})
	c := newCopier(sink)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() { c.run(context.Background(), done, func(error) {}); close(finished) }()
	c.put([]byte("one"))
	// "one" is taken by the copier, which then blocks; the rest replace one
	// another in the slot.
	eventually(t, "the copier to take the first text", func() bool { return len(c.slot) == 0 })
	for _, s := range []string{"two", "three", "four"} {
		c.put([]byte(s))
	}
	close(block)
	eventually(t, "both copies", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 2
	})
	close(done)
	<-finished
	if !slices.Equal(got, []string{"one", "four"}) {
		t.Fatalf("copied %q", got)
	}
}

type sinkFunc func(context.Context, []byte) error

func (f sinkFunc) SetText(ctx context.Context, text []byte) error { return f(ctx, text) }

// fakeImages is an ImageSource with a fixed image.
type fakeImages struct {
	mu    sync.Mutex
	img   []byte
	reads int
}

func (f *fakeImages) Image(context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.img, nil
}

// fakeUpload is a PutImageFunc whose answers the test controls.
type fakeUpload struct {
	mu      sync.Mutex
	calls   [][]byte
	res     wire.PutImageResult
	err     error
	release chan struct{} // when not nil, uploads wait for it
	started chan struct{}
}

func (f *fakeUpload) put(ctx context.Context, png []byte) (*wire.PutImageResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, png)
	release, started, res, err := f.release, f.started, f.res, f.err
	f.mu.Unlock()
	if started != nil {
		started <- struct{}{}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &res, err
}

func (f *fakeUpload) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type pasteRig struct {
	*harness
	c      *dconn
	images *fakeImages
	up     *fakeUpload
}

func startPaste(t *testing.T, img []byte, res wire.PutImageResult, tune func(*fakeUpload)) *pasteRig {
	t.Helper()
	r := &pasteRig{images: &fakeImages{img: img}, up: &fakeUpload{res: res}}
	if tune != nil {
		tune(r.up)
	}
	keys := [][]byte{{0x16}, []byte("\x1b[118;5u")}
	r.harness = start(t, func(o *Options) {
		o.Images, o.PutImage, o.PasteKeys = r.images, r.up.put, keys
	})
	r.c = r.d.accept(t)
	// Until the first frame the connection notice hides the viewer's own.
	r.c.send(t, frameFor(nil, mkState(40, 10, "x"), 1))
	next[*wire.Ack](t, r.c)
	return r
}

// typed collects the Input the daemon receives until it amounts to n bytes.
func typed(t *testing.T, c *dconn, n int) string {
	t.Helper()
	var b []byte
	for len(b) < n {
		b = append(b, next[*wire.Input](t, c).Data...)
	}
	return string(b)
}

// noInput fails if the daemon receives Input within d.
func noInput(t *testing.T, c *dconn, d time.Duration) {
	t.Helper()
	timeout := time.After(d)
	for {
		select {
		case m := <-c.in:
			if in, ok := m.(*wire.Input); ok {
				t.Fatalf("unexpected input %q", in.Data)
			}
		case <-timeout:
			return
		}
	}
}

func TestPasteWithoutImage(t *testing.T) {
	r := startPaste(t, nil, wire.PutImageResult{}, nil)
	began := time.Now()
	r.term.type_(t, "a\x16b")
	if got := typed(t, r.c, 3); got != "a\x16b" {
		t.Fatalf("daemon got %q", got)
	}
	if d := time.Since(began); d > time.Second {
		t.Fatalf("key took %v", d)
	}
	if r.up.count() != 0 {
		t.Fatal("uploaded without an image")
	}
}

func TestPasteUploadsBeforeKey(t *testing.T) {
	img := []byte("\x89PNG image")
	r := startPaste(t, img, wire.PutImageResult{Path: "/rt/paste/x.png", Clipboard: true}, func(u *fakeUpload) {
		u.release = make(chan struct{})
		u.started = make(chan struct{}, 1)
	})
	r.term.type_(t, "before")
	if got := typed(t, r.c, 6); got != "before" {
		t.Fatalf("daemon got %q", got)
	}
	r.term.type_(t, "\x1b[118;5u")
	<-r.up.started
	r.term.type_(t, "after")
	r.term.type_(t, "\x16") // a second paste key, of the same image
	r.term.type_(t, "end")
	noInput(t, r.c, 100*time.Millisecond)
	close(r.up.release)
	want := "\x1b[118;5uafter\x16end"
	if got := typed(t, r.c, len(want)); got != want {
		t.Fatalf("daemon got %q, want %q", got, want)
	}
	if r.up.count() != 1 || !bytes.Equal(r.up.calls[0], img) {
		t.Fatalf("%d uploads", r.up.count())
	}
}

func TestPastePathWhenRemoteHasNoClipboard(t *testing.T) {
	res := wire.PutImageResult{Path: "/rt/paste/abc.png"}
	t.Run("plain", func(t *testing.T) {
		r := startPaste(t, []byte("img"), res, nil)
		r.term.type_(t, "\x16x")
		want := "/rt/paste/abc.pngx"
		if got := typed(t, r.c, len(want)); got != want {
			t.Fatalf("daemon got %q", got)
		}
	})
	t.Run("bracketed", func(t *testing.T) {
		r := startPaste(t, []byte("img"), res, nil)
		st := mkState(40, 10, "x")
		st.Modes.Private = []int{25, 2004}
		r.c.send(t, frameFor(mkState(40, 10, "x"), st, 2))
		next[*wire.Ack](t, r.c)
		r.term.type_(t, "\x16")
		want := "\x1b[200~/rt/paste/abc.png\x1b[201~"
		if got := typed(t, r.c, len(want)); got != want {
			t.Fatalf("daemon got %q", got)
		}
	})
}

func TestPasteTimeout(t *testing.T) {
	old := pasteTimeout
	pasteTimeout = 200 * time.Millisecond
	t.Cleanup(func() { pasteTimeout = old })
	r := startPaste(t, []byte("img"), wire.PutImageResult{Clipboard: true}, func(u *fakeUpload) {
		u.release = make(chan struct{}) // never released
	})
	r.term.type_(t, "\x16")
	r.term.type_(t, "z")
	if got := typed(t, r.c, 2); got != "\x16z" {
		t.Fatalf("daemon got %q", got)
	}
	r.waitOutputContains("image paste timed out")
}

func TestPasteTooLarge(t *testing.T) {
	r := startPaste(t, make([]byte, wire.MaxImage+1), wire.PutImageResult{}, nil)
	r.term.type_(t, "\x16")
	if got := typed(t, r.c, 1); got != "\x16" {
		t.Fatalf("daemon got %q", got)
	}
	r.waitOutputContains("image over 20 MiB, not pasted")
	if r.up.count() != 0 {
		t.Fatal("uploaded an image over the limit")
	}
}

func TestPasteUploadFails(t *testing.T) {
	r := startPaste(t, []byte("img"), wire.PutImageResult{}, func(u *fakeUpload) {
		u.err = errors.New("daemon too old")
	})
	r.term.type_(t, "\x16")
	if got := typed(t, r.c, 1); got != "\x16" {
		t.Fatalf("daemon got %q", got)
	}
	r.waitOutputContains("image upload failed: daemon too old")
}

// A paste key inside a bracketed paste is text.
func TestPasteKeyInsidePasteIsText(t *testing.T) {
	r := startPaste(t, []byte("img"), wire.PutImageResult{Clipboard: true}, nil)
	in := "\x1b[200~a\x16b"
	r.term.type_(t, in)
	r.term.type_(t, "c\x1b[201~")
	want := in + "c\x1b[201~"
	if got := typed(t, r.c, len(want)); got != want {
		t.Fatalf("daemon got %q", got)
	}
	r.images.mu.Lock()
	defer r.images.mu.Unlock()
	if r.images.reads != 0 {
		t.Fatal("looked for an image inside a paste")
	}
}

func TestSplitBracketedPasteDoesNotWedge(t *testing.T) {
	r := startPaste(t, []byte("img"), wire.PutImageResult{Path: "/rt/paste/x.png", Clipboard: true}, nil)
	// Split both \x1b[200~ and \x1b[201~ across separate reads.
	r.term.type_(t, "\x1b[20")
	r.term.type_(t, "0~a\x16b\x1b[20")
	r.term.type_(t, "1~")
	want := "\x1b[200~a\x16b\x1b[201~"
	if got := typed(t, r.c, len(want)); got != want {
		t.Fatalf("daemon got %q, want %q", got, want)
	}
	if r.up.count() != 0 {
		t.Fatal("uploaded image for Ctrl-V inside split bracketed paste")
	}
	// A Ctrl-V after the split paste end must trigger image upload normally.
	r.term.type_(t, "\x16")
	if got := typed(t, r.c, 1); got != "\x16" {
		t.Fatalf("daemon got %q", got)
	}
	if r.up.count() != 1 {
		t.Fatalf("uploads = %d, want 1 after split paste end", r.up.count())
	}
}

func TestClipboardCopyInvalidatesSentImage(t *testing.T) {
	r := startPaste(t, []byte("img"), wire.PutImageResult{Path: "/rt/paste/x.png", Clipboard: true}, nil)
	r.term.type_(t, "\x16")
	if got := typed(t, r.c, 1); got != "\x16" {
		t.Fatalf("first paste got %q", got)
	}
	if r.up.count() != 1 {
		t.Fatalf("uploads = %d, want 1", r.up.count())
	}
	// Remote program copies text (overwriting remote clipboard); next paste
	// must re-upload the image instead of assuming it is still there.
	r.c.send(t, &wire.Event{Kind: wire.EventClipboard, Data: []byte("other")})
	r.c.send(t, frameFor(mkState(40, 10, "x"), mkState(40, 10, "y"), 2))
	next[*wire.Ack](t, r.c)

	r.term.type_(t, "\x16")
	if got := typed(t, r.c, 1); got != "\x16" {
		t.Fatalf("second paste got %q", got)
	}
	if r.up.count() != 2 {
		t.Fatalf("uploads = %d, want 2 after remote clipboard event", r.up.count())
	}
}

func TestPastePathWithSpacesQuoted(t *testing.T) {
	res := wire.PutImageResult{Path: "/my dir/paste/a'b.png"}
	r := startPaste(t, []byte("img"), res, nil)
	r.term.type_(t, "\x16")
	want := "'/my dir/paste/a'\\''b.png'"
	if got := typed(t, r.c, len(want)); got != want {
		t.Fatalf("daemon got %q, want %q", got, want)
	}
}
