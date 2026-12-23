package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/install"
)

func elfBin(machine elf.Machine, tag string) []byte {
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

func machoBin(cpu macho.Cpu, tag string) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, struct {
		Magic, Cpu, SubCpu, Type, Ncmd, Cmdsz, Flags, Reserved uint32
	}{Magic: macho.Magic64, Cpu: uint32(cpu), Type: uint32(macho.TypeExec)})
	b.WriteString(tag)
	return b.Bytes()
}

func tarGz(t *testing.T, bin []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, data := range map[string][]byte{"README.md": []byte("hi"), "telepane": bin} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

// fixture is a release: its asset files by name.
type fixture map[string][]byte

func newFixture(t *testing.T, version string) (fixture, map[Platform][]byte) {
	t.Helper()
	bins := map[Platform][]byte{
		{"linux", "amd64"}:  elfBin(elf.EM_X86_64, "la"),
		{"linux", "arm64"}:  elfBin(elf.EM_AARCH64, "lr"),
		{"darwin", "arm64"}: machoBin(macho.CpuArm64, "dr"),
		{"darwin", "amd64"}: machoBin(macho.CpuAmd64, "da"),
	}
	f := fixture{}
	var sums strings.Builder
	for p, b := range bins {
		name := ArchiveName(version, p)
		f[name] = tarGz(t, b)
		fmt.Fprintf(&sums, "%s  %s\n", install.SHA256Hex(f[name]), name)
	}
	f[ChecksumsName] = []byte(sums.String())
	return f, bins
}

// fakeRunner stands in for gh and git/go.
type fakeRunner struct {
	files  fixture
	tag    string
	authOK bool
	calls  [][]string
}

func (r *fakeRunner) run(_ context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	switch {
	case name == "gh" && args[0] == "auth":
		if !r.authOK {
			return nil, errors.New("not logged in")
		}
		return nil, nil
	case name == "gh" && args[0] == "release" && args[1] == "view":
		return []byte(r.tag + "\n"), nil
	case name == "gh" && args[0] == "release" && args[1] == "download":
		var out string
		var pats []string
		for i, a := range args {
			switch a {
			case "--dir":
				out = args[i+1]
			case "--pattern":
				pats = append(pats, args[i+1])
			}
		}
		for _, p := range pats {
			data, ok := r.files[p]
			if !ok {
				return nil, fmt.Errorf("no assets match %s", p)
			}
			if err := os.WriteFile(filepath.Join(out, p), data, 0o644); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %v", args)
}

func TestGitHubViaGH(t *testing.T) {
	files, bins := newFixture(t, "v1.2.3")
	r := &fakeRunner{files: files, tag: "v1.2.3", authOK: true}
	g := &GitHub{Run: r.run, HaveGH: func() bool { return true }}
	v, err := g.Resolve(context.Background())
	if err != nil || v != "v1.2.3" {
		t.Fatalf("Resolve = %q, %v", v, err)
	}
	want := []Platform{{"linux", "amd64"}, {"darwin", "arm64"}}
	got, err := g.Fetch(context.Background(), v, want)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("fetched %d platforms, want only the 2 asked for", len(got))
	}
	for _, p := range want {
		if !bytes.Equal(got[p], bins[p]) {
			t.Errorf("%s: wrong binary", p)
		}
	}
	// Only the needed archives and the checksums were asked for.
	var patterns []string
	for _, c := range r.calls {
		if len(c) > 2 && c[1] == "release" && c[2] == "download" {
			for i, a := range c {
				if a == "--pattern" {
					patterns = append(patterns, c[i+1])
				}
			}
		}
	}
	slices.Sort(patterns)
	wantPats := []string{ChecksumsName, ArchiveName("v1.2.3", want[0]), ArchiveName("v1.2.3", want[1])}
	slices.Sort(wantPats)
	if !slices.Equal(patterns, wantPats) {
		t.Errorf("patterns = %v, want %v", patterns, wantPats)
	}
}

func TestGitHubChecksumMismatchAndWrongPlatform(t *testing.T) {
	files, _ := newFixture(t, "v1.0.0")
	p := Platform{"linux", "amd64"}
	t.Run("tampered archive", func(t *testing.T) {
		bad := fixture{}
		for k, v := range files {
			bad[k] = v
		}
		bad[ArchiveName("v1.0.0", p)] = tarGz(t, elfBin(elf.EM_X86_64, "evil"))
		g := &GitHub{Run: (&fakeRunner{files: bad, authOK: true}).run, HaveGH: func() bool { return true }}
		if _, err := g.Fetch(context.Background(), "v1.0.0", []Platform{p}); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("archive holds another platform", func(t *testing.T) {
		bad := fixture{}
		name := ArchiveName("v1.0.0", p)
		bad[name] = tarGz(t, machoBin(macho.CpuArm64, "x"))
		bad[ChecksumsName] = []byte(install.SHA256Hex(bad[name]) + "  " + name + "\n")
		g := &GitHub{Run: (&fakeRunner{files: bad, authOK: true}).run, HaveGH: func() bool { return true }}
		if _, err := g.Fetch(context.Background(), "v1.0.0", []Platform{p}); err == nil || !strings.Contains(err.Error(), "binary is for darwin/arm64") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("missing checksums entry", func(t *testing.T) {
		bad := fixture{ChecksumsName: []byte(""), ArchiveName("v1.0.0", p): files[ArchiveName("v1.0.0", p)]}
		g := &GitHub{Run: (&fakeRunner{files: bad, authOK: true}).run, HaveGH: func() bool { return true }}
		if _, err := g.Fetch(context.Background(), "v1.0.0", []Platform{p}); err == nil {
			t.Error("accepted without a checksum")
		}
	})
}

// apiServer serves the GitHub REST API for one release.
func apiServer(t *testing.T, tag string, files fixture, wantToken string) *httptest.Server {
	t.Helper()
	ids := map[string]string{}
	names := slices.Sorted(func(yield func(string) bool) {
		for n := range files {
			if !yield(n) {
				return
			}
		}
	})
	var assets []string
	for i, n := range names {
		id := fmt.Sprint(100 + i)
		ids[id] = n
		assets = append(assets, fmt.Sprintf(`{"id":%s,"name":%q}`, id, n))
	}
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if wantToken == "" {
				if r.Header.Get("Authorization") != "" {
					http.Error(w, "unexpected authorization header", http.StatusBadRequest)
					return
				}
			} else if r.Header.Get("Authorization") != "Bearer "+wantToken {
				http.Error(w, "bad credentials", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	rel := auth(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"tag_name":%q,"assets":[%s]}`, tag, strings.Join(assets, ","))
	})
	mux.HandleFunc("/repos/danhper/telepane/releases/latest", rel)
	mux.HandleFunc("/repos/danhper/telepane/releases/tags/"+tag, rel)
	mux.HandleFunc("/repos/danhper/telepane/releases/assets/", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/octet-stream" {
			http.Error(w, "wrong accept", http.StatusBadRequest)
			return
		}
		n, ok := ids[strings.TrimPrefix(r.URL.Path, "/repos/danhper/telepane/releases/assets/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(files[n])
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestGitHubViaAPI(t *testing.T) {
	files, bins := newFixture(t, "v2.0.0")
	p := Platform{"darwin", "amd64"}

	t.Run("public without gh or token", func(t *testing.T) {
		srv := apiServer(t, "v2.0.0", files, "")
		g := &GitHub{API: srv.URL, HaveGH: func() bool { return false }}
		v, err := g.Resolve(context.Background())
		if err != nil || v != "v2.0.0" {
			t.Fatalf("Resolve = %q, %v", v, err)
		}
		got, err := g.Fetch(context.Background(), v, []Platform{p})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got[p], bins[p]) {
			t.Error("wrong binary")
		}
	})

	t.Run("with token", func(t *testing.T) {
		srv := apiServer(t, "v2.0.0", files, "tok")
		g := &GitHub{Token: "tok", API: srv.URL, HaveGH: func() bool { return false }}
		v, err := g.Resolve(context.Background())
		if err != nil || v != "v2.0.0" {
			t.Fatalf("Resolve = %q, %v", v, err)
		}
		got, err := g.Fetch(context.Background(), v, []Platform{p})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got[p], bins[p]) {
			t.Error("wrong binary")
		}

		g.Token = "wrong"
		if _, err := g.Fetch(context.Background(), v, []Platform{p}); err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
			t.Errorf("wrong token: %v", err)
		}
	})

	t.Run("rate limited without token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "API rate limit exceeded", http.StatusForbidden)
		}))
		t.Cleanup(srv.Close)
		g := &GitHub{API: srv.URL, HaveGH: func() bool { return false }}
		if _, err := g.Resolve(context.Background()); err == nil || !strings.Contains(err.Error(), "rate limit") {
			t.Errorf("rate limit error = %v", err)
		}
	})
}

func TestGitHubFallsBackToAPIWhenGHIsNotLoggedIn(t *testing.T) {
	files, _ := newFixture(t, "v2.0.0")
	srv := apiServer(t, "v2.0.0", files, "")
	r := &fakeRunner{authOK: false}
	g := &GitHub{API: srv.URL, Run: r.run, HaveGH: func() bool { return true }}
	if _, err := g.Fetch(context.Background(), "v2.0.0", []Platform{{"linux", "arm64"}}); err != nil {
		t.Fatal(err)
	}
}

func TestResolveExplicitVersion(t *testing.T) {
	g := &GitHub{Version: "v0.3.1"}
	if v, err := g.Resolve(context.Background()); err != nil || v != "v0.3.1" {
		t.Errorf("Resolve = %q, %v", v, err)
	}
	for _, bad := range []string{"0.3.1", "latest", "v1", "v1.2.3/../x", "v1.2.3 --flag"} {
		if _, err := (&GitHub{Version: bad}).Resolve(context.Background()); err == nil {
			t.Errorf("version %q accepted", bad)
		}
	}
}

func TestBuild(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	run := func(_ context.Context, d string, env []string, name string, args ...string) ([]byte, error) {
		calls = append(calls, append(slices.Clone(env), append([]string{name}, args...)...))
		if name == "git" {
			return []byte("v0.2.0-3-gabc-dirty\n"), nil
		}
		var goos, goarch string
		for _, e := range env {
			if v, ok := strings.CutPrefix(e, "GOOS="); ok {
				goos = v
			}
			if v, ok := strings.CutPrefix(e, "GOARCH="); ok {
				goarch = v
			}
		}
		out := args[slices.Index(args, "-o")+1]
		bin := elfBin(elf.EM_X86_64, "")
		if goos == "darwin" {
			bin = machoBin(macho.CpuArm64, "")
		}
		if goarch == "arm64" && goos == "linux" {
			bin = elfBin(elf.EM_AARCH64, "")
		}
		return nil, os.WriteFile(out, bin, 0o755)
	}
	b := &Build{Dir: dir, Run: run}
	v, err := b.Resolve(context.Background())
	if err != nil || v != "v0.2.0-3-gabc-dirty" {
		t.Fatalf("Resolve = %q, %v", v, err)
	}
	got, err := b.Fetch(context.Background(), v, []Platform{{"linux", "amd64"}, {"darwin", "arm64"}})
	if err != nil || len(got) != 2 {
		t.Fatalf("Fetch = %v, %v", got, err)
	}
	joined := fmt.Sprint(calls[len(calls)-1])
	for _, want := range []string{"CGO_ENABLED=0", "GOOS=darwin", "GOARCH=arm64", "-trimpath", "internal/cli.Version=" + v} {
		if !strings.Contains(joined, want) {
			t.Errorf("go build call %v lacks %q", calls[len(calls)-1], want)
		}
	}

	// A build for the wrong platform (here: the fake always makes x86-64
	// Linux for linux/arm64 requests below) is caught.
	bad := &Build{Dir: dir, Run: func(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, error) {
		return nil, os.WriteFile(args[slices.Index(args, "-o")+1], elfBin(elf.EM_X86_64, ""), 0o755)
	}}
	if _, err := bad.Fetch(context.Background(), "dev", []Platform{{"linux", "arm64"}}); err == nil {
		t.Error("wrong-platform build accepted")
	}
	if _, err := (&Build{Dir: t.TempDir(), Run: run}).Fetch(context.Background(), "dev", []Platform{{"linux", "amd64"}}); err == nil || !strings.Contains(err.Error(), "source tree") {
		t.Errorf("outside a source tree: %v", err)
	}
	// git failing falls back to dev.
	nogit := &Build{Dir: dir, Run: func(context.Context, string, []string, string, ...string) ([]byte, error) {
		return nil, errors.New("no git")
	}}
	if v, _ := nogit.Resolve(context.Background()); v != "dev" {
		t.Errorf("Resolve without git = %q", v)
	}
}
