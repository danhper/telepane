package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// fakeClipboard records the images put on it.
type fakeClipboard struct {
	mu    sync.Mutex
	paths []string
	err   error
}

func (f *fakeClipboard) SetImage(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.paths = append(f.paths, path)
	return nil
}

// fakePNG returns n bytes that start like a PNG, distinct per seed.
func fakePNG(n int, seed byte) []byte {
	b := bytes.Repeat([]byte{seed}, n)
	copy(b, pngMagic)
	return b
}

func rpcOpts(r *running) rpcclient.Options {
	return rpcclient.Options{Addr: r.Addr().String(), Host: "test"}
}

func TestPutImage(t *testing.T) {
	srv := tmuxtest.Start(t)
	clip := &fakeClipboard{}
	r := start(t, Options{Target: srv.Target, NoAuth: true, Clipboard: clip})
	ctx := context.Background()

	// Larger than one chunk: it travels in three.
	img := fakePNG(2*wire.ImageChunk+123, 1)
	res, err := rpcclient.PutImage(ctx, rpcOpts(r), img)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(img)
	want := filepath.Join(r.dir, "paste", hex.EncodeToString(sum[:])+".png")
	if res.Path != want || !res.Clipboard {
		t.Fatalf("result %+v, want path %s on the clipboard", res, want)
	}
	got, err := os.ReadFile(want)
	if err != nil || !bytes.Equal(got, img) {
		t.Fatalf("stored image differs (%d bytes, %v)", len(got), err)
	}
	st, _ := os.Stat(want)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("image mode %v, want 0600", st.Mode().Perm())
	}
	if dst, _ := os.Stat(filepath.Dir(want)); dst.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode %v, want 0700", dst.Mode().Perm())
	}
	if clip.paths[0] != want {
		t.Fatalf("clipboard got %q", clip.paths)
	}
	if n := r.uploading.Load(); n != 0 {
		t.Fatalf("%d bytes still reserved after the upload", n)
	}

	// Without a clipboard the image is still stored.
	clip.err = errors.New("no display")
	res, err = rpcclient.PutImage(ctx, rpcOpts(r), fakePNG(100, 2))
	if err != nil || res.Clipboard || res.Path == "" {
		t.Fatalf("got %+v, %v; want a stored image not on the clipboard", res, err)
	}
}

func TestPutImagePrunes(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	var paths []string
	for i := range keepImages + 5 {
		res, err := rpcclient.PutImage(context.Background(), rpcOpts(r), fakePNG(64, byte(i)))
		if err != nil {
			t.Fatal(err)
		}
		if res.Clipboard {
			t.Fatal("no clipboard configured, but the result says the image is on it")
		}
		paths = append(paths, res.Path)
		// Modification times must differ for the order to be known.
		old := time.Now().Add(time.Duration(i-100) * time.Second)
		_ = os.Chtimes(res.Path, old, old)
	}
	entries, _ := os.ReadDir(filepath.Join(r.dir, "paste"))
	if len(entries) != keepImages {
		t.Fatalf("%d files kept, want %d", len(entries), keepImages)
	}
	for i, p := range paths {
		_, err := os.Stat(p)
		if kept := err == nil; kept != (i >= 5) {
			t.Fatalf("image %d kept=%v", i, kept)
		}
	}
}

func TestPutImageRejects(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	put := func(size, off int64, data []byte) *wire.Response {
		return c.call(wire.MethodPutImage, wire.PutImageParams{Size: size, Offset: off, Data: data})
	}
	expectErr := func(resp *wire.Response, substr string) {
		t.Helper()
		if resp.OK || !strings.Contains(resp.Error, substr) {
			t.Fatalf("got ok=%v %q, want an error with %q", resp.OK, resp.Error, substr)
		}
	}
	expectErr(put(wire.MaxImage+1, 0, []byte{1}), "is not between")
	expectErr(put(10, 4, []byte{1}), "first chunk must have offset 0")
	expectErr(put(4, 0, []byte("abcd")), "not a PNG")
	if resp := put(20, 0, fakePNG(8, 0)); !resp.OK {
		t.Fatal(resp.Error)
	}
	expectErr(put(20, 4, fakePNG(4, 0)), "does not continue")
	// The upload was dropped with its error.
	expectErr(put(20, 8, fakePNG(4, 0)), "first chunk must have offset 0")
	if resp := put(12, 0, fakePNG(8, 0)); !resp.OK {
		t.Fatal(resp.Error)
	}
	expectErr(put(12, 8, fakePNG(8, 0)), "past the image size")
	if n := r.uploading.Load(); n != 0 {
		t.Fatalf("%d bytes still reserved", n)
	}

	// Uploads in progress are bounded across connections.
	var conns []net.Conn
	for i := range maxUploadBytes/wire.MaxImage + 1 {
		nc, wc := dial(t, r.Addr().String())
		if _, err := wire.ClientHandshake(wc, &wire.Hello{Kind: wire.KindRPC}); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, nc)
		cc := &rpcClient{t: t, c: wc}
		resp := cc.call(wire.MethodPutImage, wire.PutImageParams{Size: wire.MaxImage, Data: fakePNG(16, 0)})
		if i < maxUploadBytes/wire.MaxImage {
			if !resp.OK {
				t.Fatalf("upload %d: %s", i, resp.Error)
			}
			continue
		}
		expectErr(resp, "too many images")
	}
	// A connection that goes away gives back what it held.
	for _, nc := range conns {
		_ = nc.Close()
	}
	tmuxtest.Eventually(t, "reservations released", func() bool { return r.uploading.Load() == 0 })
}

func TestPutImageIdleTimeoutReleasesReservation(t *testing.T) {
	setTiming(t, &rpcIdleTimeout, 80*time.Millisecond)
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	resp := c.call(wire.MethodPutImage, wire.PutImageParams{Size: 1024, Data: fakePNG(16, 0)})
	if !resp.OK {
		t.Fatalf("first chunk failed: %s", resp.Error)
	}
	if got := r.uploading.Load(); got != 1024 {
		t.Fatalf("reserved = %d, want 1024", got)
	}
	// Stop sending chunks; the idle read deadline must close the RPC session
	// and release the reserved upload memory.
	tmuxtest.Eventually(t, "idle upload released", func() bool { return r.uploading.Load() == 0 })
}
