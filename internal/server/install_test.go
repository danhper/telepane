package server

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// hostBinary is an executable for this platform: the test binary itself.
func hostBinary(t *testing.T) []byte {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// installRig is a daemon whose "own executable" is a file in a temp dir.
type installRig struct {
	*running
	exe string
	c   *rpcClient
}

func startInstall(t *testing.T, managed bool, mod func(*InstallOptions)) *installRig {
	t.Helper()
	srv := tmuxtest.Start(t)
	exe := filepath.Join(t.TempDir(), "telepane")
	if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	io := InstallOptions{
		Executable:   func() (string, error) { return exe, nil },
		Managed:      func() bool { return managed },
		RestartDelay: 10 * time.Millisecond,
	}
	if mod != nil {
		mod(&io)
	}
	r := start(t, Options{Target: srv.Target, NoAuth: true, Install: io})
	return &installRig{running: r, exe: exe, c: newRPC(t, r)}
}

func (g *installRig) send(p wire.InstallBinaryParams) (*wire.InstallBinaryResult, *wire.Response) {
	g.c.t.Helper()
	resp := g.c.call(wire.MethodInstallBinary, p)
	if !resp.OK {
		return nil, resp
	}
	var res wire.InstallBinaryResult
	if err := wire.Unmarshal(resp.Result, &res); err != nil {
		g.c.t.Fatal(err)
	}
	return &res, resp
}

// upload sends bin in chunks of n bytes and returns the last response.
func (g *installRig) upload(id string, bin []byte, n int, first ...func(*wire.InstallBinaryParams)) (*wire.InstallBinaryResult, *wire.Response) {
	g.c.t.Helper()
	sum := sha256.Sum256(bin)
	var res *wire.InstallBinaryResult
	var resp *wire.Response
	for off := 0; off < len(bin); off += n {
		end := min(off+n, len(bin))
		p := wire.InstallBinaryParams{Upload: id, Offset: int64(off), Data: bin[off:end]}
		if off == 0 {
			p.Size, p.SHA256 = int64(len(bin)), sum[:]
			for _, f := range first {
				f(&p)
			}
		}
		if res, resp = g.send(p); res == nil {
			return nil, resp
		}
	}
	return res, resp
}

func (g *installRig) leftovers() []string {
	entries, _ := os.ReadDir(filepath.Dir(g.exe))
	var out []string
	for _, e := range entries {
		if e.Name() != "telepane" && e.Name() != "telepane.old" {
			out = append(out, e.Name())
		}
	}
	return out
}

func (g *installRig) wantUntouched(t *testing.T) {
	t.Helper()
	if got, _ := os.ReadFile(g.exe); string(got) != "old binary" {
		t.Errorf("executable was changed (%d bytes)", len(got))
	}
	if l := g.leftovers(); len(l) > 0 {
		t.Errorf("temporary files left behind: %v", l)
	}
}

func TestInstallBinaryChunkedAndRestart(t *testing.T) {
	g := startInstall(t, true, nil)
	bin := hostBinary(t)
	res, resp := g.upload("up1", bin, 1<<20)
	if res == nil {
		t.Fatalf("install-binary: %s", resp.Error)
	}
	if !res.Done || !res.Restarting || res.Received != int64(len(bin)) {
		t.Errorf("result = %+v", res)
	}
	got, _ := os.ReadFile(g.exe)
	if !bytes.Equal(got, bin) {
		t.Error("executable does not hold the uploaded binary")
	}
	if old, _ := os.ReadFile(g.exe + ".old"); string(old) != "old binary" {
		t.Error("previous binary was not kept as .old")
	}
	if st, _ := os.Stat(g.exe); st.Mode()&0o111 == 0 {
		t.Error("executable is not executable")
	}
	select {
	case err := <-g.done:
		if err != ErrRestart {
			t.Errorf("Run returned %v, want ErrRestart", err)
		}
		g.done <- nil
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not stop for the restart")
	}
}

func TestInstallBinaryNotManagedDoesNotExit(t *testing.T) {
	g := startInstall(t, false, nil)
	res, resp := g.upload("up1", hostBinary(t), wire.InstallChunkSize)
	if res == nil {
		t.Fatalf("install-binary: %s", resp.Error)
	}
	if !res.Done || res.Restarting {
		t.Errorf("result = %+v, want done without restart", res)
	}
	select {
	case err := <-g.done:
		t.Fatalf("daemon stopped: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestInstallBinaryRefusals(t *testing.T) {
	bin := hostBinary(t)
	other := "amd64"
	if runtime.GOARCH == "amd64" {
		other = "arm64"
	}
	script := []byte("#!/bin/sh\n")
	scriptSum := sha256.Sum256(script)
	tests := []struct {
		name string
		mod  func(*InstallOptions)
		data []byte
		edit func(*wire.InstallBinaryParams)
		want string
	}{
		{"wrong platform", func(o *InstallOptions) { o.GOARCH = other }, bin, nil, "binary is for"},
		{"bad checksum", nil, bin, func(p *wire.InstallBinaryParams) { p.SHA256 = make([]byte, 32) }, "checksum mismatch"},
		{"oversize", nil, bin, func(p *wire.InstallBinaryParams) { p.Size = wire.MaxInstallSize + 1 }, "over the limit"},
		{"no size", nil, bin, func(p *wire.InstallBinaryParams) { p.Size = 0 }, "announce the size"},
		{"no checksum", nil, bin, func(p *wire.InstallBinaryParams) { p.SHA256 = nil }, "sha256"},
		{"no id", nil, bin, func(p *wire.InstallBinaryParams) { p.Upload = "" }, "bad upload id"},
		{"not an executable", nil, script, func(p *wire.InstallBinaryParams) { p.SHA256 = scriptSum[:] }, "not an ELF or Mach-O"},
		{"more than announced", nil, bin, func(p *wire.InstallBinaryParams) { p.Size = 5 }, "more data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := startInstall(t, false, tt.mod)
			var edits []func(*wire.InstallBinaryParams)
			if tt.edit != nil {
				edits = append(edits, tt.edit)
			}
			res, resp := g.upload("u", tt.data, 1<<20, edits...)
			if res != nil {
				t.Fatalf("accepted: %+v", res)
			}
			if !strings.Contains(resp.Error, tt.want) {
				t.Errorf("error = %q, want it to mention %q", resp.Error, tt.want)
			}
			g.wantUntouched(t)
		})
	}
}

func TestInstallBinaryRefusalFreesTheDaemon(t *testing.T) {
	g := startInstall(t, false, nil)
	bin := hostBinary(t)
	if res, _ := g.upload("bad", bin, 1<<20, func(p *wire.InstallBinaryParams) { p.SHA256 = make([]byte, 32) }); res != nil {
		t.Fatal("bad checksum accepted")
	}
	if res, resp := g.upload("good", bin, 1<<20); res == nil || !res.Done {
		t.Errorf("upload after a refusal: %v", resp)
	}
}

func TestInstallBinaryOneUploadAtATime(t *testing.T) {
	g := startInstall(t, false, nil)
	bin := hostBinary(t)
	sum := sha256.Sum256(bin)
	half := len(bin) / 2
	if res, resp := g.send(wire.InstallBinaryParams{Upload: "a", Data: bin[:half], Size: int64(len(bin)), SHA256: sum[:]}); res == nil || res.Received != int64(half) {
		t.Fatalf("first chunk: %v", resp)
	}
	// A second client cannot start another upload.
	other := newRPC(t, g.running)
	resp := other.call(wire.MethodInstallBinary, wire.InstallBinaryParams{Upload: "b", Data: bin[:10], Size: int64(len(bin)), SHA256: sum[:]})
	if resp.OK || !strings.Contains(resp.Error, "another upload") {
		t.Errorf("second upload: ok=%v err=%q", resp.OK, resp.Error)
	}
	// A chunk at the wrong offset ends the first upload and cleans up.
	if res, resp := g.send(wire.InstallBinaryParams{Upload: "a", Offset: int64(half) + 5, Data: bin[half:]}); res != nil || !strings.Contains(resp.Error, "expected") {
		t.Errorf("wrong offset: %v", resp)
	}
	g.wantUntouched(t)
	if res, resp := g.upload("c", bin, wire.InstallChunkSize); res == nil || !res.Done {
		t.Errorf("upload after the dropped one: %v", resp)
	}
}

func TestInstallBinaryStalledUploadIsDropped(t *testing.T) {
	g := startInstall(t, false, func(o *InstallOptions) { o.IdleTimeout = 50 * time.Millisecond })
	bin := hostBinary(t)
	sum := sha256.Sum256(bin)
	if res, resp := g.send(wire.InstallBinaryParams{Upload: "a", Data: bin[:100], Size: int64(len(bin)), SHA256: sum[:]}); res == nil {
		t.Fatal(resp.Error)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(g.leftovers()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("stalled upload's file still there: %v", g.leftovers())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Another upload may start: "a" no longer holds the daemon. Only its first
	// chunk is sent, since the 50 ms idle limit would be shorter than the gap
	// between chunks on a loaded machine.
	if res, resp := g.send(wire.InstallBinaryParams{Upload: "b", Data: bin[:100], Size: int64(len(bin)), SHA256: sum[:]}); res == nil {
		t.Errorf("new upload after the timeout: %s", resp.Error)
	}
}

func TestOldDaemonAnswersUnknownMethod(t *testing.T) {
	// The server answers any method it does not know like this.
	r := start(t, Options{Target: tmuxtest.Start(t).Target, NoAuth: true})
	resp := newRPC(t, r).call("no-such-method", nil)
	if resp.OK || !strings.HasPrefix(resp.Error, "unknown method") {
		t.Errorf("response = %+v", resp)
	}
}

func TestIsSystemdService(t *testing.T) {
	if !isSystemdService("abc123", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/telepane.service\n") {
		t.Error("real telepane.service cgroup was rejected")
	}
	if isSystemdService("abc123", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/tmux-spawn.scope\n") {
		t.Error("inherited INVOCATION_ID in interactive shell falsely matched")
	}
	if isSystemdService("", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/telepane.service\n") {
		t.Error("empty INVOCATION_ID falsely matched")
	}
}
