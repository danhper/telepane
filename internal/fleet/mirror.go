package fleet

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/wire"
)

const (
	maxMirrorFile  = 1 << 20
	mirrorDebounce = 50 * time.Millisecond
)

// mirrorWatcher watches one mirrored directory tree and reports regular files
// that match the include globs. All its state belongs to the run goroutine.
type mirrorWatcher struct {
	m      config.Mirror
	rescan time.Duration
	log    *slog.Logger
	emit   func(*wire.StateFile)

	w       *fsnotify.Watcher
	watched map[string]bool      // directories with a watch
	known   map[string]fileState // slash-relative path -> last sent state
	pending map[string]time.Time // absolute path -> debounce deadline
}

type fileState struct {
	size int64
	mod  time.Time
	data []byte
}

func newMirrorWatcher(m config.Mirror, rescan time.Duration, log *slog.Logger, emit func(*wire.StateFile)) *mirrorWatcher {
	if log == nil {
		log = slog.Default()
	}
	return &mirrorWatcher{
		m: m, rescan: rescan, log: log, emit: emit,
		watched: map[string]bool{},
		known:   map[string]fileState{},
		pending: map[string]time.Time{},
	}
}

func (mw *mirrorWatcher) run(ctx context.Context) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		mw.log.Warn("fleet: cannot watch mirror, rescanning only", "mirror", mw.m.Name, "err", err)
	} else {
		mw.w = w
		defer func() { _ = w.Close() }()
	}
	var events <-chan fsnotify.Event
	var errs <-chan error
	if w != nil {
		events, errs = w.Events, w.Errors
	}

	mw.scan()
	rescan := time.NewTicker(mw.rescan)
	defer rescan.Stop()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
				delete(mw.watched, ev.Name)
			}
			// The deadline counts from the first event, so a file that is
			// written continuously is still reported.
			if _, ok := mw.pending[ev.Name]; !ok {
				mw.pending[ev.Name] = time.Now().Add(mirrorDebounce)
			}
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			mw.log.Debug("fleet: mirror watcher error", "mirror", mw.m.Name, "err", err)
			mw.scan() // events may have been lost
		case <-rescan.C:
			mw.scan()
		case <-timer.C:
		}
		mw.flush()
		if next, ok := mw.nextDeadline(); ok {
			timer.Reset(max(time.Until(next), time.Millisecond))
		}
	}
}

func (mw *mirrorWatcher) nextDeadline() (time.Time, bool) {
	var next time.Time
	for _, d := range mw.pending {
		if next.IsZero() || d.Before(next) {
			next = d
		}
	}
	return next, !next.IsZero()
}

// flush handles every path whose debounce time has passed.
func (mw *mirrorWatcher) flush() {
	now := time.Now()
	for p, d := range mw.pending {
		if now.Before(d) {
			continue
		}
		delete(mw.pending, p)
		mw.check(p, true)
	}
}

// rel returns the slash-separated path of abs below the mirror root.
func (mw *mirrorWatcher) rel(abs string) (string, bool) {
	r, err := filepath.Rel(mw.m.Path, abs)
	if err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(r), true
}

func (mw *mirrorWatcher) matches(rel string) bool {
	if len(mw.m.Include) == 0 {
		return true
	}
	for _, pat := range mw.m.Include {
		if ok, _ := path.Match(pat, rel); ok {
			return true
		}
	}
	return false
}

// check brings one path up to date. force re-reads a file even when its size
// and mtime are unchanged, as an event says something happened to it.
func (mw *mirrorWatcher) check(abs string, force bool) {
	rel, ok := mw.rel(abs)
	if !ok {
		return
	}
	info, err := os.Lstat(abs)
	if err != nil {
		mw.forget(rel)
		// A removed directory takes its files with it.
		prefix := rel + "/"
		for k := range mw.known {
			if strings.HasPrefix(k, prefix) {
				mw.forget(k)
			}
		}
		return
	}
	switch {
	case info.IsDir():
		mw.scanDir(abs)
	case info.Mode().IsRegular():
		mw.checkFile(abs, rel, info, force)
	default:
		mw.forget(rel) // symlinks and special files are not mirrored
	}
}

func (mw *mirrorWatcher) forget(rel string) {
	if _, ok := mw.known[rel]; !ok {
		return
	}
	delete(mw.known, rel)
	mw.emit(&wire.StateFile{Channel: mw.m.Name, Path: rel, Deleted: true})
}

func (mw *mirrorWatcher) checkFile(abs, rel string, info fs.FileInfo, force bool) {
	if !mw.matches(rel) || info.Size() > maxMirrorFile {
		mw.forget(rel)
		return
	}
	old, had := mw.known[rel]
	if had && !force && old.size == info.Size() && old.mod.Equal(info.ModTime()) {
		return
	}
	data, ok := mw.readFile(abs, info)
	if !ok {
		return
	}
	if had && bytes.Equal(old.data, data) {
		mw.known[rel] = fileState{size: info.Size(), mod: info.ModTime(), data: old.data}
		return
	}
	mw.known[rel] = fileState{size: info.Size(), mod: info.ModTime(), data: data}
	mw.emit(&wire.StateFile{Channel: mw.m.Name, Path: rel, Data: data, ModTime: info.ModTime().Unix()})
}

// readFile reads a regular file that stays below the mirror root: the file
// opened must be the one that was inspected, and its directory must not lead
// out of the root through a symlink.
func (mw *mirrorWatcher) readFile(abs string, info fs.FileInfo) ([]byte, bool) {
	if !contained(mw.m.Path, filepath.Dir(abs)) {
		return nil, false
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !os.SameFile(fi, info) || !fi.Mode().IsRegular() {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMirrorFile+1))
	if err != nil || len(data) > maxMirrorFile {
		return nil, false
	}
	return data, true
}

// scan walks the whole tree: adds missing watches, picks up files the watcher
// missed and forgets files that are gone. It also copes with a root that does
// not exist yet.
func (mw *mirrorWatcher) scan() {
	seen := map[string]bool{}
	root := mw.m.Path
	if info, err := os.Lstat(root); err == nil && info.IsDir() {
		mw.walk(root, seen)
	}
	for rel := range mw.known {
		if !seen[rel] {
			mw.forget(rel)
		}
	}
	for d := range mw.watched {
		if _, err := os.Lstat(d); err != nil {
			delete(mw.watched, d)
		}
	}
}

// scanDir handles a directory that appeared or changed.
func (mw *mirrorWatcher) scanDir(dir string) {
	seen := map[string]bool{}
	mw.walk(dir, seen)
	prefix := ""
	if r, ok := mw.rel(dir); ok {
		prefix = r + "/"
	}
	for rel := range mw.known {
		if strings.HasPrefix(rel, prefix) && !seen[rel] {
			mw.forget(rel)
		}
	}
}

func (mw *mirrorWatcher) walk(dir string, seen map[string]bool) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			mw.watch(p)
			return nil
		}
		if !d.Type().IsRegular() { // WalkDir does not follow symlinks
			return nil
		}
		rel, ok := mw.rel(p)
		if !ok {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if mw.matches(rel) && info.Size() <= maxMirrorFile {
			seen[rel] = true
		}
		mw.checkFile(p, rel, info, false)
		return nil
	})
}

func (mw *mirrorWatcher) watch(dir string) {
	if mw.w == nil || mw.watched[dir] {
		return
	}
	if err := mw.w.Add(dir); err == nil {
		mw.watched[dir] = true
	}
}
