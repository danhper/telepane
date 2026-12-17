package fleet

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

func TestEndToEndInventory(t *testing.T) {
	srv := tmuxtest.Start(t)
	pub := newTestPublisher(t, srv.Target)
	runPublisher(t, pub)
	ts := startServer(t, pub, "")
	cache := &Cache{Dir: t.TempDir()}
	runSubscriber(t, cache, ts.addr)

	h := waitHost(t, cache, "connected with the first pane", func(h HostFile) bool {
		return h.Connected && h.TmuxRunning && len(h.Panes) == 1
	})
	if h.Addr != ts.addr || h.Version != "v-test" || h.Seq == 0 || h.Time == 0 || h.LastSeen == 0 || h.Error != "" {
		t.Errorf("host file = %+v", h)
	}

	if h.OS != runtime.GOOS || h.Arch != runtime.GOARCH {
		t.Errorf("platform = %s/%s, want %s/%s", h.OS, h.Arch, runtime.GOOS, runtime.GOARCH)
	}

	w := srv.NewWindow("sleep 86400")
	h = waitHost(t, cache, "new window", func(h HostFile) bool { return hasPane(h, w) })
	srv.Run("kill-window", "-t", w)
	h2 := waitHost(t, cache, "closed window gone", func(h HostFile) bool { return !hasPane(h, w) })
	if h2.Seq <= h.Seq {
		t.Errorf("seq did not increase: %d -> %d", h.Seq, h2.Seq)
	}
}

func TestPublisherSeqOnlyOnChange(t *testing.T) {
	srv := tmuxtest.Start(t)
	pub := newTestPublisher(t, srv.Target)
	ctx := context.Background()
	pub.poll(ctx)
	first := pub.Inventory()
	if !first.TmuxRunning || len(first.Panes) != 1 || first.Host != "alpha" {
		t.Fatalf("inventory = %+v", first)
	}
	pub.poll(ctx)
	if got := pub.Inventory(); got.Seq != first.Seq {
		t.Fatalf("seq changed from %d to %d without a change", first.Seq, got.Seq)
	}
	srv.NewWindow("sleep 86400")
	pub.poll(ctx)
	if got := pub.Inventory(); got.Seq <= first.Seq || len(got.Panes) != 2 {
		t.Fatalf("seq %d -> %d, panes %d", first.Seq, got.Seq, len(got.Panes))
	}
}

func TestPublisherNoServer(t *testing.T) {
	pub := newTestPublisher(t, noTmux(t))
	pub.poll(context.Background())
	inv := pub.Inventory()
	if inv.TmuxRunning || len(inv.Panes) != 0 || inv.Seq == 0 || inv.Time == 0 {
		t.Fatalf("inventory = %+v", inv)
	}
}

func TestMirrorPropagates(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "sub"), 0o755))
	must(os.WriteFile(filepath.Join(src, "before.json"), []byte("one"), 0o644))
	must(os.WriteFile(filepath.Join(src, "sub", "deep.json"), []byte("deep"), 0o644))
	must(os.WriteFile(filepath.Join(src, "skip.txt"), []byte("no"), 0o644))
	must(os.WriteFile(filepath.Join(src, "huge.json"), make([]byte, maxMirrorFile+1), 0o644))
	outside := t.TempDir()
	must(os.WriteFile(filepath.Join(outside, "secret.json"), []byte("secret"), 0o644))
	must(os.Symlink(filepath.Join(outside, "secret.json"), filepath.Join(src, "link.json")))
	must(os.Symlink(outside, filepath.Join(src, "linkdir")))

	pub := newTestPublisher(t, noTmux(t), config.Mirror{Name: "state", Path: src, Include: []string{"*.json", "sub/*.json"}})
	runPublisher(t, pub)
	ts := startServer(t, pub, "")
	cache := &Cache{Dir: t.TempDir()}
	runSubscriber(t, cache, ts.addr)

	m := func(parts ...string) string { return mirrorPath(cache, append([]string{"state"}, parts...)...) }
	tmuxtest.Eventually(t, "files present before connect", func() bool {
		return fileEquals(m("before.json"), "one") && fileEquals(m("sub", "deep.json"), "deep")
	})
	// Synced marker was processed (the host is connected and nothing else came).
	for _, p := range []string{"skip.txt", "huge.json", "link.json", "linkdir"} {
		if exists(m(p)) {
			t.Errorf("%s was mirrored", p)
		}
	}

	// Create, modify, delete.
	must(os.WriteFile(filepath.Join(src, "new.json"), []byte("n1"), 0o644))
	tmuxtest.Eventually(t, "create", func() bool { return fileEquals(m("new.json"), "n1") })
	must(os.WriteFile(filepath.Join(src, "new.json"), []byte("n2"), 0o644))
	tmuxtest.Eventually(t, "modify", func() bool { return fileEquals(m("new.json"), "n2") })
	must(os.Remove(filepath.Join(src, "new.json")))
	tmuxtest.Eventually(t, "delete", func() bool { return !exists(m("new.json")) })

	// A directory created later, with a file already in it.
	must(os.MkdirAll(filepath.Join(src, "sub", "later"), 0o755))
	must(os.WriteFile(filepath.Join(src, "sub", "later.json"), []byte("l"), 0o644))
	tmuxtest.Eventually(t, "file in new subdirectory", func() bool { return fileEquals(m("sub", "later.json"), "l") })
	must(os.RemoveAll(filepath.Join(src, "sub")))
	tmuxtest.Eventually(t, "removed directory", func() bool { return !exists(m("sub", "deep.json")) && !exists(m("sub")) })

	// Mode of what we wrote.
	if fi, err := os.Stat(m("before.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mirrored file mode = %v, %v", fi, err)
	}
}

func TestMirrorDirectoryCreatedLater(t *testing.T) {
	src := filepath.Join(t.TempDir(), "not-yet", "state")
	pub := newTestPublisher(t, noTmux(t), config.Mirror{Name: "state", Path: src})
	runPublisher(t, pub)
	ts := startServer(t, pub, "")
	cache := &Cache{Dir: t.TempDir()}
	runSubscriber(t, cache, ts.addr)
	waitHost(t, cache, "connected", func(h HostFile) bool { return h.Connected })

	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "file in directory that appeared", func() bool {
		return fileEquals(mirrorPath(cache, "state", "a"), "x")
	})
}

func TestStaleMirrorRemovedAfterSync(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "keep"), []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	pub := newTestPublisher(t, noTmux(t), config.Mirror{Name: "state", Path: src})
	runPublisher(t, pub)
	ts := startServer(t, pub, "")
	cache := &Cache{Dir: t.TempDir()}

	// Left over from an earlier run.
	stale := mirrorPath(cache, "state", "old", "gone")
	other := mirrorPath(cache, "oldchannel", "x")
	for _, p := range []string{stale, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runSubscriber(t, cache, ts.addr)
	tmuxtest.Eventually(t, "stale files removed, current kept", func() bool {
		return fileEquals(mirrorPath(cache, "state", "keep"), "k") && !exists(stale) && !exists(other) &&
			!exists(filepath.Dir(stale))
	})

	// A file deleted at the source while the link is down disappears on
	// reconnect.
	ts.stop()
	waitHost(t, cache, "disconnected", func(h HostFile) bool { return !h.Connected })
	if !exists(mirrorPath(cache, "state", "keep")) {
		t.Fatal("mirror dropped while disconnected")
	}
	if err := os.Remove(filepath.Join(src, "keep")); err != nil {
		t.Fatal(err)
	}
	// Wait until the publisher has noticed, so the restarted listener's
	// snapshot lacks the file.
	tmuxtest.Eventually(t, "publisher notices removal", func() bool {
		pub.mu.Lock()
		defer pub.mu.Unlock()
		return len(pub.files) == 0
	})
	startServer(t, pub, ts.addr)
	tmuxtest.Eventually(t, "file removed after reconnect", func() bool { return !exists(mirrorPath(cache, "state", "keep")) })
}

func TestReconnectAfterListenerRestart(t *testing.T) {
	srv := tmuxtest.Start(t)
	pub := newTestPublisher(t, srv.Target)
	runPublisher(t, pub)
	ts := startServer(t, pub, "")
	cache := &Cache{Dir: t.TempDir()}
	runSubscriber(t, cache, ts.addr)
	waitHost(t, cache, "connected", func(h HostFile) bool { return h.Connected && len(h.Panes) == 1 })

	ts.stop()
	h := waitHost(t, cache, "marked disconnected", func(h HostFile) bool { return !h.Connected })
	if h.Error == "" || len(h.Panes) != 1 {
		t.Errorf("disconnected host file should keep panes and say why: %+v", h)
	}

	w := srv.NewWindow("sleep 86400")
	startServer(t, pub, ts.addr)
	h = waitHost(t, cache, "reconnected", func(h HostFile) bool { return h.Connected && hasPane(h, w) })
	if h.Error != "" {
		t.Errorf("error after reconnect: %q", h.Error)
	}
}

func TestSilentPeerIsDeclaredDead(t *testing.T) {
	ln := listenLoopback(t)
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer nc.Close()
				c := wire.NewConn(nc)
				h, err := wire.ReadHello(c)
				if err != nil {
					return
				}
				_ = wire.Accept(c, h, &wire.HelloAck{Host: "alpha"})
				// Never answers pings.
				buf := make([]byte, 4096)
				for {
					if _, err := nc.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	cache := &Cache{Dir: t.TempDir()}
	s := NewSubscriber(SubscriberOptions{Host: "alpha", Addr: ln.Addr().String(), Self: "bravo", Cache: cache})
	s.pingEvery, s.deadAfter = 50*time.Millisecond, 300*time.Millisecond
	s.backoffMin, s.backoffMax = time.Hour, time.Hour // observe the first failure only
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitHost(t, cache, "connected", func(h HostFile) bool { return h.Connected })
	h := waitHost(t, cache, "declared dead", func(h HostFile) bool { return !h.Connected })
	if !strings.Contains(h.Error, "no data") {
		t.Errorf("error = %q", h.Error)
	}
}

func TestSlowSubscriberDoesNotBlockOthers(t *testing.T) {
	src := t.TempDir()
	pub := newTestPublisher(t, noTmux(t), config.Mirror{Name: "state", Path: src})
	runPublisher(t, pub)
	ts := startServer(t, pub, "")

	// A subscriber that handshakes and then never reads.
	nc := dialLoopback(t, ts.addr)
	sc := wire.NewConn(nc)
	if _, err := wire.ClientHandshake(sc, &wire.Hello{Kind: wire.KindFleet, Host: "stuck"}); err != nil {
		t.Fatal(err)
	}

	cache := &Cache{Dir: t.TempDir()}
	runSubscriber(t, cache, ts.addr)
	waitHost(t, cache, "connected", func(h HostFile) bool { return h.Connected })

	// Enough data to fill the stuck peer's socket buffers many times over.
	payload := make([]byte, 900<<10)
	for i := range 60 {
		payload[0] = byte(i)
		name := "f" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".bin"
		if err := os.WriteFile(filepath.Join(src, name), payload, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "marker"), []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmuxtest.Eventually(t, "healthy subscriber keeps receiving", func() bool {
		return fileEquals(mirrorPath(cache, "state", "marker"), "done")
	})
	// The poller still runs and bumps the inventory.
	before := pub.Inventory().Seq
	pub.mu.Lock()
	pub.inv.TmuxRunning = !pub.inv.TmuxRunning
	pub.mu.Unlock()
	pub.poll(context.Background())
	if pub.Inventory().Seq <= before {
		t.Error("poller blocked")
	}
}
