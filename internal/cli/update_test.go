package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/release"
	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/wire"
)

func fakeELF(machine elf.Machine, tag string) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT), 0})
	b.Write(make([]byte, 8))
	h := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(machine), Version: uint32(elf.EV_CURRENT), Ehsize: 64}
	var hb bytes.Buffer
	_ = binary.Write(&hb, binary.LittleEndian, h)
	b.Write(hb.Bytes()[16:])
	b.WriteString(tag)
	return b.Bytes()
}

type fakeSource struct {
	version string
	bins    map[release.Platform][]byte
	fetched []release.Platform
	err     error
}

func (f *fakeSource) Resolve(context.Context) (string, error) { return f.version, f.err }
func (f *fakeSource) Fetch(_ context.Context, _ string, ps []release.Platform) (map[release.Platform][]byte, error) {
	f.fetched = ps
	out := map[release.Platform][]byte{}
	for _, p := range ps {
		out[p] = f.bins[p]
	}
	return out, nil
}

// uploadSink collects what update sends to one daemon.
type uploadSink struct {
	addr   string
	chunks []wire.InstallBinaryParams
	data   []byte
}

type updateRig struct {
	d     *updateDeps
	src   *fakeSource
	out   *bytes.Buffer
	exe   string
	sinks map[string]*uploadSink
	// errFor makes the upload to an address fail.
	errFor     map[string]error
	restarted  int
	restartErr error
	installed  bool
}

func newUpdateRig(t *testing.T, hosts []fleet.HostFile) *updateRig {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "telepane")
	if err := os.WriteFile(exe, []byte("old local"), 0o755); err != nil {
		t.Fatal(err)
	}
	local := release.Platform{OS: "linux", Arch: "amd64"}
	r := &updateRig{
		out: &bytes.Buffer{}, exe: exe, sinks: map[string]*uploadSink{}, errFor: map[string]error{}, installed: true,
		src: &fakeSource{version: "v2.0.0", bins: map[release.Platform][]byte{
			local:                        fakeELF(elf.EM_X86_64, "amd"),
			{OS: "linux", Arch: "arm64"}: fakeELF(elf.EM_AARCH64, "arm"),
		}},
	}
	r.d = &updateDeps{
		Source:     r.src,
		Hosts:      func() ([]fleet.HostFile, error) { return hosts, nil },
		Executable: func() (string, error) { return exe, nil },
		RestartLocal: func() (bool, error) {
			if !r.installed {
				return false, nil
			}
			r.restarted++
			return true, r.restartErr
		},
		Upload: func(_ context.Context, addr string, p wire.InstallBinaryParams) (*wire.InstallBinaryResult, error) {
			if err := r.errFor[addr]; err != nil {
				return nil, err
			}
			s := r.sinks[addr]
			if s == nil {
				s = &uploadSink{addr: addr}
				r.sinks[addr] = s
			}
			s.chunks = append(s.chunks, p)
			s.data = append(s.data, p.Data...)
			done := p.Offset+int64(len(p.Data)) == s.chunks[0].Size
			return &wire.InstallBinaryResult{Received: int64(len(s.data)), Done: done, Restarting: done}, nil
		},
		LocalHost: "here",
		Current:   "v1.0.0",
		Platform:  local,
		In:        strings.NewReader("y\n"),
		Out:       r.out,
	}
	return r
}

func peers() []fleet.HostFile {
	return []fleet.HostFile{
		{Host: "duvel", Addr: "100.64.0.2:29808", Connected: true, Version: "v1.0.0", OS: "linux", Arch: "arm64"},
		{Host: "oldie", Addr: "100.64.0.3:29808", Connected: true, Version: "v0.1.0"},
		{Host: "asleep", Addr: "100.64.0.4:29808", Version: "v1.0.0", OS: "linux", Arch: "amd64"},
		{Host: "fresh", Addr: "100.64.0.5:29808", Connected: true, Version: "v2.0.0", OS: "linux", Arch: "amd64"},
	}
}

func TestUpdateLocalOnly(t *testing.T) {
	r := newUpdateRig(t, nil)
	if err := runUpdate(context.Background(), r.d, updateOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(r.exe); !bytes.Equal(got, fakeELF(elf.EM_X86_64, "amd")) {
		t.Error("local binary not replaced")
	}
	if got, _ := os.ReadFile(r.exe + ".old"); string(got) != "old local" {
		t.Error("previous binary not kept")
	}
	if r.restarted != 1 {
		t.Errorf("service restarted %d times", r.restarted)
	}
	if len(r.sinks) != 0 {
		t.Error("uploaded to a peer without --hosts")
	}
	if len(r.src.fetched) != 1 {
		t.Errorf("fetched %v, want only the local platform", r.src.fetched)
	}
}

func TestUpdateNoServiceTellsToRestart(t *testing.T) {
	r := newUpdateRig(t, nil)
	r.installed = false
	if err := runUpdate(context.Background(), r.d, updateOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.out.String(), "restart the daemon yourself") {
		t.Errorf("output:\n%s", r.out)
	}
}

func TestUpdateRestartFailureIsAnError(t *testing.T) {
	r := newUpdateRig(t, nil)
	r.restartErr = errors.New("launchctl exploded")
	err := runUpdate(context.Background(), r.d, updateOptions{Yes: true})
	if err == nil || !strings.Contains(r.out.String(), "launchctl exploded") {
		t.Errorf("err = %v, output:\n%s", err, r.out)
	}
}

func TestUpdateAllHosts(t *testing.T) {
	r := newUpdateRig(t, peers())
	err := runUpdate(context.Background(), r.d, updateOptions{Yes: true, Hosts: "all"})
	if err != nil {
		t.Fatalf("%v\n%s", err, r.out)
	}
	s := r.sinks["100.64.0.2:29808"]
	if s == nil || !bytes.Equal(s.data, fakeELF(elf.EM_AARCH64, "arm")) {
		t.Fatalf("duvel did not get the arm64 binary: %+v", s)
	}
	sum := sha256.Sum256(s.data)
	if s.chunks[0].Offset != 0 || s.chunks[0].Size != int64(len(s.data)) || !bytes.Equal(s.chunks[0].SHA256, sum[:]) || s.chunks[0].Version != "v2.0.0" {
		t.Errorf("first chunk = %+v", s.chunks[0])
	}
	if len(r.sinks) != 1 {
		t.Errorf("uploaded to %d daemons, want only duvel (others are old, offline or current)", len(r.sinks))
	}
	out := r.out.String()
	for _, want := range []string{"oldie", "too old", "asleep", "offline", "fresh", "up to date"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestUpdateChunksLargeBinary(t *testing.T) {
	r := newUpdateRig(t, peers())
	big := append(fakeELF(elf.EM_AARCH64, ""), bytes.Repeat([]byte{7}, 2*wire.InstallChunkSize+123)...)
	r.src.bins[release.Platform{OS: "linux", Arch: "arm64"}] = big
	if err := runUpdate(context.Background(), r.d, updateOptions{Yes: true, Hosts: "duvel", SkipLocal: true}); err != nil {
		t.Fatal(err)
	}
	s := r.sinks["100.64.0.2:29808"]
	if len(s.chunks) != 3 {
		t.Fatalf("%d chunks, want 3", len(s.chunks))
	}
	var off int64
	for i, c := range s.chunks {
		if c.Offset != off || len(c.Data) > wire.InstallChunkSize || c.Upload != s.chunks[0].Upload {
			t.Errorf("chunk %d: offset %d (want %d), %d bytes", i, c.Offset, off, len(c.Data))
		}
		if (i == 0) != (c.Size != 0) {
			t.Errorf("chunk %d: Size = %d", i, c.Size)
		}
		off += int64(len(c.Data))
	}
	if !bytes.Equal(s.data, big) {
		t.Error("reassembled binary differs")
	}
	if got, _ := os.ReadFile(r.exe); string(got) != "old local" {
		t.Error("--skip-local still touched the local binary")
	}
}

func TestUpdateOldPeerAndOfflinePeerAreNotFatal(t *testing.T) {
	r := newUpdateRig(t, peers())
	r.errFor["100.64.0.2:29808"] = &rpcclient.RemoteError{Msg: `unknown method "install-binary"`}
	err := runUpdate(context.Background(), r.d, updateOptions{Yes: true, Hosts: "duvel"})
	if err == nil || !strings.Contains(err.Error(), "1 machine") {
		t.Errorf("err = %v", err)
	}
	out := r.out.String()
	if !strings.Contains(out, "duvel: failed: daemon too old") {
		t.Errorf("output:\n%s", out)
	}
	// This machine is still updated.
	if got, _ := os.ReadFile(r.exe); bytes.Equal(got, []byte("old local")) {
		t.Error("local update skipped after a peer failed")
	}
}

func TestUpdateRefusalFromDaemonIsReported(t *testing.T) {
	r := newUpdateRig(t, peers())
	r.errFor["100.64.0.2:29808"] = &rpcclient.RemoteError{Msg: "install-binary: checksum mismatch; nothing installed"}
	err := runUpdate(context.Background(), r.d, updateOptions{Yes: true, Hosts: "duvel", SkipLocal: true})
	if err == nil || !strings.Contains(r.out.String(), "checksum mismatch") {
		t.Errorf("err = %v, output:\n%s", err, r.out)
	}
}

func TestUpdateDryRunPrintsPlanOnly(t *testing.T) {
	r := newUpdateRig(t, peers())
	if err := runUpdate(context.Background(), r.d, updateOptions{DryRun: true, Hosts: "all"}); err != nil {
		t.Fatal(err)
	}
	out := r.out.String()
	for _, want := range []string{
		"HOST", "PLATFORM", "here (this machine)", "linux/amd64", "v1.0.0 -> v2.0.0",
		"duvel", "linux/arm64", "oldie", "skipped: daemon too old",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Proceed?") || strings.Contains(out, "fetching") {
		t.Errorf("dry run went on:\n%s", out)
	}
	if len(r.src.fetched) != 0 || len(r.sinks) != 0 || r.restarted != 0 {
		t.Error("dry run fetched, uploaded or restarted")
	}
	if got, _ := os.ReadFile(r.exe); string(got) != "old local" {
		t.Error("dry run replaced the binary")
	}
}

func TestUpdateConfirmation(t *testing.T) {
	for _, tt := range []struct {
		answer  string
		updated bool
	}{{"y\n", true}, {"yes\n", true}, {"n\n", false}, {"\n", false}, {"", false}} {
		r := newUpdateRig(t, nil)
		r.d.In = strings.NewReader(tt.answer)
		err := runUpdate(context.Background(), r.d, updateOptions{})
		got, _ := os.ReadFile(r.exe)
		if updated := !bytes.Equal(got, []byte("old local")); updated != tt.updated {
			t.Errorf("answer %q: updated = %v (err %v)", tt.answer, updated, err)
		}
		if !tt.updated && err == nil {
			t.Errorf("answer %q: no error", tt.answer)
		}
		if !strings.Contains(r.out.String(), "Proceed? [y/N]") {
			t.Errorf("answer %q: no prompt", tt.answer)
		}
	}
}

func TestUpdateUpToDateAndFromBuild(t *testing.T) {
	r := newUpdateRig(t, nil)
	r.d.Current = "v2.0.0"
	if err := runUpdate(context.Background(), r.d, updateOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.out.String(), "nothing to update") || len(r.src.fetched) != 0 {
		t.Errorf("output:\n%s", r.out)
	}
	// A build is installed even when the version string is the same.
	r.d.Always = true
	if err := runUpdate(context.Background(), r.d, updateOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(r.exe); string(got) == "old local" {
		t.Error("build not installed")
	}
}

func TestUpdateHostSelection(t *testing.T) {
	r := newUpdateRig(t, peers())
	if err := runUpdate(context.Background(), r.d, updateOptions{DryRun: true, Hosts: "Duvel"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.out.String(), "oldie") {
		t.Error("unselected host in the plan")
	}
	err := runUpdate(context.Background(), r.d, updateOptions{DryRun: true, Hosts: "nope"})
	if err == nil || !strings.Contains(err.Error(), "unknown host") || !strings.Contains(err.Error(), "duvel") {
		t.Errorf("unknown host: %v", err)
	}
	if err := runUpdate(context.Background(), r.d, updateOptions{DryRun: true, SkipLocal: true}); err == nil {
		t.Error("--skip-local without --hosts accepted")
	}
	// Duplicate host names and the local host name in --hosts are accepted
	// without duplicating targets.
	r.out.Reset()
	if err := runUpdate(context.Background(), r.d, updateOptions{DryRun: true, Hosts: "duvel,Duvel," + r.d.LocalHost}); err != nil {
		t.Fatalf("dedup/local host: %v", err)
	}
	if got := strings.Count(r.out.String(), "duvel"); got != 1 {
		t.Errorf("duvel appeared %d times in plan:\n%s", got, r.out)
	}
}

func TestPrintHostsShowsPlatform(t *testing.T) {
	var b bytes.Buffer
	printHosts(&b, []hostsEntry{
		{Host: "new", Version: "v2", OS: "linux", Arch: "arm64", Connected: true},
		{Host: "old", Version: "v1", Connected: true},
	})
	out := b.String()
	if !strings.Contains(out, "PLATFORM") || !strings.Contains(out, "linux/arm64") {
		t.Errorf("output:\n%s", out)
	}
}
