package viewer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// TextSink receives text a program in the remote pane copied.
type TextSink interface {
	SetText(ctx context.Context, text []byte) error
}

// ImageSource reads an image from this machine's clipboard.
type ImageSource interface {
	// Image returns the PNG image on the clipboard, or nil when there is
	// none.
	Image(ctx context.Context) ([]byte, error)
}

// PutImageFunc uploads an image to the daemon's host, on a connection of its
// own, and says where it went.
type PutImageFunc func(ctx context.Context, png []byte) (*wire.PutImageResult, error)

// Timing of clipboard work. Variables so that tests can shorten them.
var (
	// copyTimeout bounds setting the local clipboard.
	copyTimeout = 5 * time.Second
	// pasteTimeout bounds an image paste, from the key to the upload's end.
	// Keys typed meanwhile wait, so it is short.
	pasteTimeout = 5 * time.Second
)

// copier sets the local clipboard off the paint path. Only the latest text
// waits; one that arrives while an older one waits replaces it.
type copier struct {
	sink TextSink
	slot chan []byte
}

func newCopier(sink TextSink) *copier {
	return &copier{sink: sink, slot: make(chan []byte, 1)}
}

// put hands text to the copier without waiting.
func (c *copier) put(text []byte) {
	for {
		select {
		case c.slot <- text:
			return
		default:
		}
		select {
		case <-c.slot:
		default:
		}
	}
}

func (c *copier) run(ctx context.Context, done <-chan struct{}, report func(error)) {
	for {
		select {
		case text := <-c.slot:
			cctx, cancel := context.WithTimeout(ctx, copyTimeout)
			err := c.sink.SetText(cctx, text)
			cancel()
			if err != nil {
				report(err)
			}
		case <-done:
			return
		}
	}
}

// osc52 is the sequence that asks a terminal to set its clipboard to text.
func osc52(text []byte) []byte {
	return fmt.Appendf(nil, "\x1b]52;c;%s\x07", base64.StdEncoding.EncodeToString(text))
}

var (
	pasteStart = []byte("\x1b[200~")
	pasteEnd   = []byte("\x1b[201~")
)

// bracketTracker follows bracketed paste markers (\x1b[200~ and \x1b[201~)
// across arbitrary read boundaries without holding bytes back.
type bracketTracker struct {
	in   bool
	tail [6]byte
	n    int
}

func (t *bracketTracker) reset() {
	t.in = false
	t.n = 0
}

func (t *bracketTracker) step(b byte) {
	if t.n < len(t.tail) {
		t.tail[t.n] = b
		t.n++
	} else {
		copy(t.tail[:], t.tail[1:])
		t.tail[len(t.tail)-1] = b
	}
	if t.n == len(pasteStart) {
		if bytes.Equal(t.tail[:], pasteStart) {
			t.in = true
		} else if bytes.Equal(t.tail[:], pasteEnd) {
			t.in = false
		}
	}
}

// pasteState is an image paste in progress: the paste key and everything
// typed after it wait until the image is on the remote.
type pasteState struct {
	active bool
	gen    uint64
	held   []byte
	keyLen int
	cancel context.CancelFunc
}

type pasteOutcome int

const (
	pasteNoImage pasteOutcome = iota
	pasteTooLarge
	pasteFailed
	pasteDone
)

type pasteResult struct {
	gen     uint64
	outcome pasteOutcome
	size    int
	sum     [32]byte
	res     *wire.PutImageResult
	err     error
}

// sentImage is the last image uploaded, so that pasting it again does not
// upload it again.
type sentImage struct {
	sum [32]byte
	res *wire.PutImageResult
}

func (v *viewer) pasteEnabled() bool {
	return v.o.Images != nil && v.o.PutImage != nil && len(v.o.PasteKeys) > 0
}

// findPasteKey returns where the first paste key in chunk starts and its
// length, or -1. Keys inside a bracketed paste are text, not keys; whether
// one is open is followed across chunks (including markers split across reads)
// up to the key found.
func (v *viewer) findPasteKey(chunk []byte) (int, int) {
	if !v.pasteEnabled() {
		return -1, 0
	}
	for i := 0; i < len(chunk); i++ {
		if !v.pasteBracket.in {
			rest := chunk[i:]
			for _, k := range v.o.PasteKeys {
				if bytes.HasPrefix(rest, k) {
					return i, len(k)
				}
			}
		}
		v.pasteBracket.step(chunk[i])
	}
	return -1, 0
}

// startPaste holds held, which starts with a paste key of keyLen bytes, and
// looks for an image on the clipboard to upload before the key goes.
func (v *viewer) startPaste(held []byte, keyLen int) {
	v.pasteGen++
	// pasteTimer, not a deadline of ctx, ends a paste that takes too long,
	// so that the loop decides what happens; ending the paste cancels ctx.
	ctx, cancel := context.WithCancel(v.runCtx)
	v.paste = pasteState{active: true, gen: v.pasteGen, held: slices.Clone(held), keyLen: keyLen, cancel: cancel}
	v.pasteTimer.Reset(pasteTimeout)
	gen, last := v.pasteGen, v.sent
	v.wg.Add(1)
	go func() {
		defer v.wg.Done()
		r := v.fetchAndUpload(ctx, last)
		r.gen = gen
		select {
		case v.pasteCh <- r:
		case <-v.runCtx.Done():
		}
	}()
}

func (v *viewer) fetchAndUpload(ctx context.Context, last *sentImage) pasteResult {
	img, err := v.o.Images.Image(ctx)
	if err != nil {
		v.log.Debug("reading the clipboard image failed", "err", err)
		return pasteResult{outcome: pasteNoImage}
	}
	if len(img) == 0 {
		return pasteResult{outcome: pasteNoImage}
	}
	if len(img) > wire.MaxImage {
		return pasteResult{outcome: pasteTooLarge, size: len(img)}
	}
	sum := sha256.Sum256(img)
	if last != nil && last.sum == sum {
		return pasteResult{outcome: pasteDone, sum: sum, res: last.res}
	}
	res, err := v.o.PutImage(ctx, img)
	if err != nil {
		return pasteResult{outcome: pasteFailed, err: err}
	}
	return pasteResult{outcome: pasteDone, sum: sum, res: res}
}

// onPasteResult sends the held input once the image is where the remote
// program will look for it.
func (v *viewer) onPasteResult(r pasteResult) error {
	if r.outcome == pasteDone && r.res != nil {
		v.sent = &sentImage{sum: r.sum, res: r.res}
	}
	if !v.paste.active || r.gen != v.paste.gen {
		return nil
	}
	key := v.paste.held[:v.paste.keyLen]
	var err error
	switch r.outcome {
	case pasteTooLarge:
		v.log.Debug("clipboard image too large", "bytes", r.size)
		err = v.notice(fmt.Sprintf("image over %d MiB, not pasted", wire.MaxImage>>20))
	case pasteFailed:
		v.log.Debug("image upload failed", "err", r.err)
		err = v.notice("image upload failed: " + r.err.Error())
	case pasteDone:
		if !r.res.Clipboard {
			// The remote host has no clipboard the program could read: give
			// it the file instead, as a paste of its path.
			if v.state != nil && slices.Contains(v.state.Modes.Private, 2004) {
				key = slices.Concat(pasteStart, []byte(r.res.Path), pasteEnd)
			} else {
				key = []byte(shellQuotePath(r.res.Path))
			}
		}
	}
	v.endPaste(key)
	return err
}

func (v *viewer) onPasteTimeout() error {
	if !v.paste.active {
		return nil
	}
	v.endPaste(v.paste.held[:v.paste.keyLen])
	return v.notice("image paste timed out")
}

// endPaste sends key in place of the held paste key, then what was typed
// after it, which may hold the next paste key.
func (v *viewer) endPaste(key []byte) {
	rest := v.paste.held[v.paste.keyLen:]
	v.paste.cancel()
	v.paste = pasteState{}
	v.pasteTimer.Stop()
	v.queueInput(key)
	if len(rest) > 0 {
		v.onInput(rest)
	}
}

func (v *viewer) notice(text string) error {
	v.evNotice = text
	v.evTimer.Reset(noticeTTL)
	return v.refreshNotice()
}

// shellQuotePath wraps p in single quotes when it contains whitespace or shell
// metacharacters, so pasting a path without bracketed paste does not split it.
func shellQuotePath(p string) string {
	if !strings.ContainsAny(p, " \t\n'\"\\$`()&;|<>?*[]!#~") {
		return p
	}
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}
