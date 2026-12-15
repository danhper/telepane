package fleet

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

func TestCacheHostFiles(t *testing.T) {
	c := &Cache{Dir: filepath.Join(t.TempDir(), "cache")}
	if hosts, err := c.ReadHosts(); err != nil || len(hosts) != 0 {
		t.Fatalf("empty cache: %v, %v", hosts, err)
	}
	for _, name := range []string{"charlie", "alpha", "bravo"} {
		h := &HostFile{Host: name, Addr: name + ":1", Connected: true, Panes: panesToJSON([]wire.Pane{{ID: "%1", Options: map[string]string{"@a": "b"}}})}
		if err := c.WriteHost(h); err != nil {
			t.Fatal(err)
		}
	}
	hosts, err := c.ReadHosts()
	if err != nil || len(hosts) != 3 || hosts[0].Host != "alpha" || hosts[2].Host != "charlie" {
		t.Fatalf("hosts = %+v, %v", hosts, err)
	}
	if hosts[0].Panes[0].Options["@a"] != "b" {
		t.Errorf("options lost: %+v", hosts[0].Panes[0])
	}
	fi, err := os.Stat(filepath.Join(c.Dir, "hosts", "alpha.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi, err)
	}
	di, _ := os.Stat(filepath.Join(c.Dir, "hosts"))
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v", di.Mode())
	}
	// No temp files left behind.
	entries, _ := os.ReadDir(filepath.Join(c.Dir, "hosts"))
	if len(entries) != 3 {
		t.Errorf("entries = %v", entries)
	}

	if err := c.writeMirror("alpha", "state", "a/b.json", []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveHost("alpha"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(c.Dir, "mirror", "alpha")) || exists(filepath.Join(c.Dir, "hosts", "alpha.json")) {
		t.Error("RemoveHost left files")
	}
	if err := c.RemoveHost("alpha"); err != nil {
		t.Errorf("removing twice: %v", err)
	}
	if hosts, _ := c.ReadHosts(); len(hosts) != 2 {
		t.Errorf("hosts = %+v", hosts)
	}
}

func TestHostNamesAreSanitised(t *testing.T) {
	c := &Cache{Dir: t.TempDir()}
	for _, bad := range []string{"", ".", "..", "../x", "a/b", `a\b`, ".hidden", "a\x00b"} {
		if err := c.WriteHost(&HostFile{Host: bad}); err == nil {
			t.Errorf("WriteHost accepted %q", bad)
		}
		if err := c.RemoveHost(bad); err == nil {
			t.Errorf("RemoveHost accepted %q", bad)
		}
		if err := c.writeMirror(bad, "ch", "f", nil, 0); err == nil {
			t.Errorf("writeMirror accepted host %q", bad)
		}
	}
}

func TestMirrorPathTraversalRejected(t *testing.T) {
	base := t.TempDir()
	c := &Cache{Dir: filepath.Join(base, "cache")}
	bad := []struct{ channel, path string }{
		{"state", ""},
		{"state", "/etc/passwd"},
		{"state", "../x"},
		{"state", "a/../../x"},
		{"state", "a/.."},
		{"state", ".."},
		{"state", "a//b"},
		{"state", "a/./b"},
		{"state", "a/"},
		{"state", `a\b`},
		{"state", `..\x`},
		{"state", "a\x00b"},
		{"", "f"},
		{"..", "f"},
		{".", "f"},
		{"../state", "f"},
		{"/abs", "f"},
		{"a/b", "f"},
		{`a\b`, "f"},
	}
	for _, b := range bad {
		if err := c.writeMirror("alpha", b.channel, b.path, []byte("evil"), 0); err == nil {
			t.Errorf("write accepted channel=%q path=%q", b.channel, b.path)
		}
		if err := c.removeMirror("alpha", b.channel, b.path); err == nil {
			t.Errorf("remove accepted channel=%q path=%q", b.channel, b.path)
		}
	}
	// Nothing was created anywhere in the base directory.
	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("unexpected file %s", p)
		}
		return nil
	})

	// A symlink planted inside the cache must not redirect writes.
	outside := t.TempDir()
	root := filepath.Join(c.Dir, "mirror", "alpha", "state")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := c.writeMirror("alpha", "state", "link/x", []byte("evil"), 0); err == nil {
		t.Error("write through symlink accepted")
	}
	if exists(filepath.Join(outside, "x")) {
		t.Error("file escaped through symlink")
	}

	// Legitimate names still work.
	if err := c.writeMirror("alpha", "state", "a..b/c d.json", []byte("ok"), 1_700_000_000); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(mirrorPath(c, "state", "a..b", "c d.json"))
	if err != nil || fi.ModTime().Unix() != 1_700_000_000 {
		t.Errorf("stat = %v, %v", fi, err)
	}
}

// evilPublisher handshakes and then sends whatever files it is given.
func TestSubscriberIgnoresTraversalFromPeer(t *testing.T) {
	ln := listenLoopback(t)
	base := t.TempDir()
	cache := &Cache{Dir: filepath.Join(base, "cache")}
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		c := wire.NewConn(nc)
		h, err := wire.ReadHello(c)
		if err != nil {
			return
		}
		// The peer claims to be someone else; paths must still use our name.
		_ = wire.Accept(c, h, &wire.HelloAck{Host: "../../escape"})
		_ = c.Write(&wire.Inventory{Host: "../../escape", Seq: 1, TmuxRunning: true})
		for _, f := range []wire.StateFile{
			{Channel: "state", Path: "../../../evil", Data: []byte("x")},
			{Channel: "../state", Path: "evil", Data: []byte("x")},
			{Channel: "state", Path: "/abs/evil", Data: []byte("x")},
			{Channel: "state", Path: `a\..\evil`, Data: []byte("x")},
			{Channel: "state", Path: "ok.json", Data: []byte("fine")},
		} {
			_ = c.Write(&f)
		}
		_ = c.Write(&wire.Event{Kind: wire.EventSynced})
		buf := make([]byte, 1024)
		for {
			if _, err := nc.Read(buf); err != nil {
				return
			}
		}
	}()
	runSubscriber(t, cache, ln.Addr().String())
	tmuxtest.Eventually(t, "valid file applied", func() bool {
		return fileEquals(mirrorPath(cache, "state", "ok.json"), "fine")
	})
	waitHost(t, cache, "inventory applied", func(h HostFile) bool { return h.TmuxRunning })
	var files []string
	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(base, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	want := map[string]bool{"cache/hosts/alpha.json": true, "cache/mirror/alpha/state/ok.json": true}
	for _, f := range files {
		if !want[f] {
			t.Errorf("unexpected file %s", f)
		}
	}
	if len(files) != len(want) {
		t.Errorf("files = %v", files)
	}
}

func TestPublisherPingPong(t *testing.T) {
	pub := newTestPublisher(t, noTmux(t))
	ts := startServer(t, pub, "")
	nc := dialLoopback(t, ts.addr)
	c := wire.NewConn(nc)
	if _, err := wire.ClientHandshake(c, &wire.Hello{Kind: wire.KindFleet, Host: "bravo"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(&wire.Ping{T: 42}); err != nil {
		t.Fatal(err)
	}
	var sawInv, sawSynced, sawPong bool
	for !sawInv || !sawSynced || !sawPong {
		m, err := c.Read()
		if err != nil {
			t.Fatal(err)
		}
		switch m := m.(type) {
		case *wire.Inventory:
			sawInv = true
		case *wire.Event:
			sawSynced = sawSynced || m.Kind == wire.EventSynced
		case *wire.Pong:
			if m.T != 42 {
				t.Fatalf("pong %d", m.T)
			}
			sawPong = true
		}
	}
}
