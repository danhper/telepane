package fleet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// Cache is the directory other tools read:
//
//	<Dir>/hosts/<host>.json              latest inventory and link status
//	<Dir>/mirror/<host>/<channel>/<path> files mirrored from that host
type Cache struct{ Dir string }

// HostFile is the JSON document describing one host.
type HostFile struct {
	Host string `json:"host"`
	// Addr is the address the daemon dials.
	Addr      string `json:"addr"`
	Connected bool   `json:"connected"`
	// LastSeen is the unix time we last heard from the host, 0 if never.
	LastSeen int64 `json:"last_seen"`
	// Error says why the link is down; empty while connected.
	Error       string `json:"error,omitempty"`
	Version     string `json:"version"`
	TmuxVersion string `json:"tmux_version"`
	// OS and Arch are the host's runtime.GOOS and runtime.GOARCH; empty for a
	// daemon from before they were reported.
	OS          string `json:"os,omitempty"`
	Arch        string `json:"arch,omitempty"`
	TmuxRunning bool   `json:"tmux_running"`
	// ActiveAt is the unix time the user last used the host, 0 when nobody
	// is attached to its tmux server.
	ActiveAt int64      `json:"active_at"`
	Seq      uint64     `json:"seq"`
	Time     int64      `json:"time"`
	Panes    []PaneJSON `json:"panes"`
}

// PaneJSON mirrors wire.Pane with snake_case keys.
type PaneJSON struct {
	ID              string            `json:"id"`
	Session         string            `json:"session"`
	SessionID       string            `json:"session_id"`
	Window          string            `json:"window"`
	WindowID        string            `json:"window_id"`
	WindowIndex     int               `json:"window_index"`
	Index           int               `json:"index"`
	PID             int               `json:"pid"`
	Command         string            `json:"command"`
	Path            string            `json:"path"`
	Title           string            `json:"title"`
	Cols            int               `json:"cols"`
	Rows            int               `json:"rows"`
	Active          bool              `json:"active"`
	WindowActive    bool              `json:"window_active"`
	SessionAttached int               `json:"session_attached"`
	Alt             bool              `json:"alt"`
	Dead            bool              `json:"dead"`
	Activity        int64             `json:"activity"`
	Options         map[string]string `json:"options,omitempty"`
}

func panesToJSON(panes []wire.Pane) []PaneJSON {
	out := make([]PaneJSON, len(panes))
	for i, p := range panes {
		out[i] = PaneJSON{
			ID: p.ID, Session: p.Session, SessionID: p.SessionID, Window: p.Window,
			WindowID: p.WindowID, WindowIndex: p.WindowIndex, Index: p.Index, PID: p.PID,
			Command: p.Command, Path: p.Path, Title: p.Title, Cols: p.Cols, Rows: p.Rows,
			Active: p.Active, WindowActive: p.WindowActive, SessionAttached: p.SessionAttached,
			Alt: p.Alt, Dead: p.Dead, Activity: p.Activity, Options: p.Options,
		}
	}
	return out
}

// checkName rejects names that are not a single plain path element.
func checkName(kind, name string) error {
	switch {
	case name == "" || name == "." || name == ".." || strings.HasPrefix(name, "."):
		return fmt.Errorf("fleet: invalid %s name %q", kind, name)
	case strings.ContainsAny(name, "/\\\x00"):
		return fmt.Errorf("fleet: invalid %s name %q", kind, name)
	}
	return nil
}

// checkRelPath validates a path received from another machine: relative,
// slash-separated, no empty, "." or ".." elements, no backslash.
func checkRelPath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return fmt.Errorf("fleet: invalid mirrored path %q", p)
	}
	for el := range strings.SplitSeq(p, "/") {
		if el == "" || el == "." || el == ".." {
			return fmt.Errorf("fleet: invalid mirrored path %q", p)
		}
	}
	return nil
}

func (c *Cache) hostPath(host string) string {
	return filepath.Join(c.Dir, "hosts", host+".json")
}

func (c *Cache) mirrorRoot(host string) string {
	return filepath.Join(c.Dir, "mirror", host)
}

// WriteHost stores h atomically, mode 0600.
func (c *Cache) WriteHost(h *HostFile) error {
	if err := checkName("host", h.Host); err != nil {
		return err
	}
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(c.hostPath(h.Host), append(data, '\n'), time.Time{})
}

// ReadHosts returns every host file, sorted by host. Unreadable or malformed
// files are skipped, since writers may be racing the reader.
func (c *Cache) ReadHosts() ([]HostFile, error) {
	entries, err := os.ReadDir(filepath.Join(c.Dir, "hosts"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []HostFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(c.Dir, "hosts", e.Name()))
		if err != nil {
			continue
		}
		var h HostFile
		if json.Unmarshal(data, &h) != nil || h.Host == "" {
			continue
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out, nil
}

// readHost returns the stored file of one host, or false when absent.
func (c *Cache) readHost(host string) (HostFile, bool) {
	if checkName("host", host) != nil {
		return HostFile{}, false
	}
	data, err := os.ReadFile(c.hostPath(host))
	if err != nil {
		return HostFile{}, false
	}
	var h HostFile
	if json.Unmarshal(data, &h) != nil {
		return HostFile{}, false
	}
	return h, true
}

// RemoveHost deletes a host's file and its mirror directory.
func (c *Cache) RemoveHost(host string) error {
	if err := checkName("host", host); err != nil {
		return err
	}
	err := os.Remove(c.hostPath(host))
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err2 := os.RemoveAll(c.mirrorRoot(host)); err == nil {
		err = err2
	}
	return err
}

// mirrorFile resolves where a mirrored file lives, refusing anything that
// could leave <dir>/mirror/<host>/<channel>/. The check is lexical and, since
// other software may have put symlinks there, also done on the real path.
func (c *Cache) mirrorFile(host, channel, rel string) (string, error) {
	if err := checkName("host", host); err != nil {
		return "", err
	}
	if err := checkName("channel", channel); err != nil {
		return "", err
	}
	if err := checkRelPath(rel); err != nil {
		return "", err
	}
	root := filepath.Join(c.mirrorRoot(host), channel)
	full := filepath.Join(root, filepath.FromSlash(rel))
	if r, err := filepath.Rel(root, full); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("fleet: mirrored path %q escapes its channel", rel)
	}
	return full, nil
}

// contained reports whether dir, after resolving symlinks, is inside root.
func contained(root, dir string) bool {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	r, err := filepath.Rel(realRoot, realDir)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}

// writeMirror stores one mirrored file atomically.
func (c *Cache) writeMirror(host, channel, rel string, data []byte, mod int64) error {
	full, err := c.mirrorFile(host, channel, rel)
	if err != nil {
		return err
	}
	root := filepath.Join(c.mirrorRoot(host), channel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	if !contained(root, filepath.Dir(full)) {
		return fmt.Errorf("fleet: mirrored path %q escapes its channel", rel)
	}
	if old, err := os.ReadFile(full); err == nil && bytes.Equal(old, data) {
		return nil
	}
	var mt time.Time
	if mod > 0 {
		mt = time.Unix(mod, 0)
	}
	return writeFileAtomic(full, data, mt)
}

// removeMirror deletes one mirrored file and any directories it leaves empty.
func (c *Cache) removeMirror(host, channel, rel string) error {
	full, err := c.mirrorFile(host, channel, rel)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	c.pruneEmpty(filepath.Dir(full), c.mirrorRoot(host))
	return nil
}

// pruneEmpty removes empty directories from dir upward, stopping before stop.
func (c *Cache) pruneEmpty(dir, stop string) {
	for dir != stop && strings.HasPrefix(dir, stop+string(filepath.Separator)) {
		if os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// pruneMirror deletes every mirrored file of host whose "channel/path" key is
// not in keep.
func (c *Cache) pruneMirror(host string, keep map[string]bool) {
	root := c.mirrorRoot(host)
	var stale []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if !keep[filepath.ToSlash(rel)] {
			stale = append(stale, p)
		}
		return nil
	})
	for _, p := range stale {
		_ = os.Remove(p)
		c.pruneEmpty(filepath.Dir(p), root)
	}
}

func writeFileAtomic(path string, data []byte, mod time.Time) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o600)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !mod.IsZero() {
		err = os.Chtimes(tmp, mod, mod)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
