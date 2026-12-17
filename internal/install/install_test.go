package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReplaceKeepsOldAndIsExecutable(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "telepane")
	writeFile(t, dest, "v1", 0o755)
	if err := Replace(dest, []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != "v2" {
		t.Errorf("dest = %q", got)
	}
	if got := readFile(t, dest+".old"); got != "v1" {
		t.Errorf(".old = %q", got)
	}
	if st, _ := os.Stat(dest); st.Mode().Perm()&0o111 == 0 {
		t.Error("not executable")
	}
	// A second update replaces .old with the version it replaced.
	if err := Replace(dest, []byte("v3")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest+".old"); got != "v2" {
		t.Errorf(".old after second update = %q", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("directory has %d entries, want 2", len(entries))
	}
}

func TestReplaceThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(real, "telepane")
	writeFile(t, target, "v1", 0o755)
	link := filepath.Join(dir, "telepane")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	dest, err := Resolve(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := Replace(dest, []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced")
	}
	if got := readFile(t, link); got != "v2" {
		t.Errorf("through the link = %q", got)
	}
	if got := readFile(t, target+".old"); got != "v1" {
		t.Errorf(".old = %q", got)
	}
}

func TestReplaceFailureLeavesOldBinary(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "telepane")
	writeFile(t, dest, "v1", 0o755)

	// No temp file can be created: the directory of dest does not exist.
	if err := Replace(filepath.Join(dir, "missing", "telepane"), []byte("v2")); err == nil {
		t.Error("Replace into a missing directory succeeded")
	}
	// The swap fails: the finished file is gone.
	if err := Swap(filepath.Join(dir, "does-not-exist"), dest); err == nil {
		t.Error("Swap of a missing file succeeded")
	}
	if got := readFile(t, dest); got != "v1" {
		t.Errorf("dest = %q after failures", got)
	}
	if _, err := os.Stat(dest + ".old"); err == nil {
		t.Error(".old was created by a failed swap")
	}
	// The rename fails: dest is a directory.
	dirDest := filepath.Join(dir, "adir")
	if err := os.Mkdir(dirDest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Replace(dirDest, []byte("v2")); err == nil {
		t.Error("Replace over a directory succeeded")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".new-") {
			t.Errorf("temporary file %s left behind", e.Name())
		}
	}
}

func TestChecksums(t *testing.T) {
	data := []byte("archive")
	sum := SHA256Hex(data)
	sums := ParseChecksums(sum + "  a.tar.gz\n" + strings.Repeat("0", 64) + " *b.tar.gz\nnot a line\nshort  c\n")
	if len(sums) != 2 {
		t.Fatalf("parsed %v", sums)
	}
	if err := VerifyChecksum(sums, "a.tar.gz", data); err != nil {
		t.Error(err)
	}
	if err := VerifyChecksum(sums, "b.tar.gz", data); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("wrong checksum: %v", err)
	}
	if err := VerifyChecksum(sums, "c.tar.gz", data); err == nil {
		t.Error("missing entry accepted")
	}
}

func makeTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractBinary(t *testing.T) {
	arc := makeTarGz(t, map[string]string{"telepane_v1/README.md": "docs", "telepane_v1/telepane": "the binary"})
	got, err := ExtractBinary(arc, 1<<20)
	if err != nil || string(got) != "the binary" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := ExtractBinary(arc, 5); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("over the limit: %v", err)
	}
	if _, err := ExtractBinary(makeTarGz(t, map[string]string{"README.md": "x"}), 100); err == nil {
		t.Error("archive without binary accepted")
	}
	if _, err := ExtractBinary([]byte("not gzip"), 100); err == nil {
		t.Error("garbage accepted")
	}
}

// elfHeader is the smallest header debug/elf accepts: no segments, no sections.
func elfHeader(machine elf.Machine) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT), 0})
	b.Write(make([]byte, 8))
	h := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(machine), Version: uint32(elf.EV_CURRENT), Ehsize: 64}
	// Skip the ident part of the struct, already written.
	var hb bytes.Buffer
	_ = binary.Write(&hb, binary.LittleEndian, h)
	b.Write(hb.Bytes()[16:])
	return b.Bytes()
}

func machoHeader(cpu macho.Cpu) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, struct {
		Magic, Cpu, SubCpu, Type, Ncmd, Cmdsz, Flags, Reserved uint32
	}{Magic: macho.Magic64, Cpu: uint32(cpu), Type: uint32(macho.TypeExec)})
	return b.Bytes()
}

func TestCheckPlatform(t *testing.T) {
	tests := []struct {
		name         string
		data         []byte
		goos, goarch string
		wantErr      string
	}{
		{"linux amd64", elfHeader(elf.EM_X86_64), "linux", "amd64", ""},
		{"linux arm64", elfHeader(elf.EM_AARCH64), "linux", "arm64", ""},
		{"darwin arm64", machoHeader(macho.CpuArm64), "darwin", "arm64", ""},
		{"darwin amd64", machoHeader(macho.CpuAmd64), "darwin", "amd64", ""},
		{"elf on a mac", elfHeader(elf.EM_X86_64), "darwin", "amd64", "binary is for linux/amd64"},
		{"wrong arch", elfHeader(elf.EM_AARCH64), "linux", "amd64", "binary is for linux/arm64"},
		{"macho on linux", machoHeader(macho.CpuArm64), "linux", "arm64", "binary is for darwin/arm64"},
		{"other machine", elfHeader(elf.EM_RISCV), "linux", "amd64", "unsupported machine"},
		{"script", []byte("#!/bin/sh\necho hi\n"), "linux", "amd64", "not an ELF or Mach-O"},
		{"empty", nil, "linux", "amd64", "not an ELF or Mach-O"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bin")
			writeFile(t, path, string(tt.data), 0o755)
			for name, err := range map[string]error{
				"file":  CheckPlatform(path, tt.goos, tt.goarch),
				"bytes": CheckPlatformBytes(tt.data, tt.goos, tt.goarch),
			} {
				switch {
				case tt.wantErr == "" && err != nil:
					t.Errorf("%s: %v", name, err)
				case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
					t.Errorf("%s: error = %v, want %q", name, err, tt.wantErr)
				}
			}
		})
	}
}

func TestCheckPlatformOfThisTestBinary(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckPlatform(exe, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Error(err)
	}
}
