package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// ImageClipboard puts an image file on this host's clipboard.
type ImageClipboard interface {
	SetImage(ctx context.Context, path string) error
}

const (
	// pasteDirName is where uploaded images go, under the runtime directory.
	pasteDirName = "paste"
	// keepImages is how many uploaded images are kept.
	keepImages = 20
	// maxUploadBytes bounds the image bytes all unfinished uploads together
	// hold in memory.
	maxUploadBytes = 64 << 20
	// clipboardTimeout bounds putting an image on the clipboard.
	clipboardTimeout = 5 * time.Second
)

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// upload is the image being received on one RPC connection.
type imageUpload struct {
	size int64
	data []byte
}

// release gives back the memory the upload reserved.
func (s *Server) release(u *imageUpload) {
	if u.size > 0 {
		s.uploading.Add(-u.size)
	}
	*u = imageUpload{}
}

// putImage takes one chunk of an image (see wire.PutImageParams). When the
// chunk completes the image it is stored and put on the clipboard.
func (s *Server) putImage(ctx context.Context, u *imageUpload, p wire.PutImageParams) (*wire.PutImageResult, error) {
	if p.Size <= 0 || p.Size > wire.MaxImage {
		s.release(u)
		return nil, fmt.Errorf("image size %d is not between 1 and %d bytes", p.Size, wire.MaxImage)
	}
	if len(p.Data) == 0 || len(p.Data) > wire.ImageChunk {
		s.release(u)
		return nil, fmt.Errorf("a chunk must hold 1 to %d bytes, this one has %d", wire.ImageChunk, len(p.Data))
	}
	if p.Offset == 0 {
		s.release(u)
		if s.uploading.Add(p.Size) > maxUploadBytes {
			s.uploading.Add(-p.Size)
			return nil, errors.New("too many images are being uploaded at once")
		}
		*u = imageUpload{size: p.Size, data: make([]byte, 0, p.Size)}
	}
	switch {
	case u.size == 0:
		return nil, errors.New("no upload in progress: the first chunk must have offset 0")
	case p.Size != u.size || p.Offset != int64(len(u.data)):
		s.release(u)
		return nil, fmt.Errorf("chunk at %d of %d does not continue the upload (%d of %d received)", p.Offset, p.Size, len(u.data), u.size)
	case p.Offset+int64(len(p.Data)) > u.size:
		s.release(u)
		return nil, fmt.Errorf("chunk ends past the image size %d", u.size)
	}
	u.data = append(u.data, p.Data...)
	if int64(len(u.data)) < u.size {
		return &wire.PutImageResult{}, nil
	}
	img := u.data
	s.release(u)
	if !bytes.HasPrefix(img, pngMagic) {
		return nil, errors.New("the image is not a PNG")
	}
	path, err := storeImage(filepath.Join(s.o.RuntimeDir, pasteDirName), img)
	if err != nil {
		return nil, err
	}
	res := &wire.PutImageResult{Path: path}
	if s.o.Clipboard != nil {
		cctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
		err := s.o.Clipboard.SetImage(cctx, path)
		cancel()
		if err != nil {
			s.log.Info("cannot put the pasted image on the clipboard", "err", err)
		} else {
			res.Clipboard = true
		}
	}
	return res, nil
}

// storeImage writes img to dir as <sha256>.png, readable by this user only,
// and keeps the keepImages most recent images there.
func storeImage(dir string, img []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("image directory: %w", err)
	}
	sum := sha256.Sum256(img)
	path := filepath.Join(dir, hex.EncodeToString(sum[:])+".png")
	now := time.Now()
	if st, err := os.Stat(path); err == nil && st.Size() == int64(len(img)) {
		// The same image again: make it the newest.
		_ = os.Chtimes(path, now, now)
	} else {
		tmp, err := os.CreateTemp(dir, ".upload-*")
		if err != nil {
			return "", fmt.Errorf("storing the image: %w", err)
		}
		_, werr := tmp.Write(img)
		cerr := tmp.Close()
		if werr == nil {
			werr = cerr
		}
		if werr == nil {
			werr = os.Rename(tmp.Name(), path)
		}
		if werr != nil {
			_ = os.Remove(tmp.Name())
			return "", fmt.Errorf("storing the image: %w", werr)
		}
	}
	pruneImages(dir, keepImages)
	return path, nil
}

// pruneImages removes all but the keep most recently written images in dir.
func pruneImages(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type img struct {
		name string
		mod  time.Time
	}
	var imgs []img
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".png") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		imgs = append(imgs, img{e.Name(), info.ModTime()})
	}
	slices.SortFunc(imgs, func(a, b img) int { return b.mod.Compare(a.mod) })
	for _, i := range imgs[min(keep, len(imgs)):] {
		_ = os.Remove(filepath.Join(dir, i.name))
	}
}
