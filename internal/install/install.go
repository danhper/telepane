// Package install replaces a telepane executable safely: it checks that a
// binary is for the right platform and matches its checksum, unpacks release
// archives, and swaps a new file over the old one atomically.
package install

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// BinaryName is the name of the executable inside a release archive.
const BinaryName = "telepane"

// SHA256Hex returns the hex sha256 of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ParseChecksums reads a checksums.txt in `sha256sum` format: a hex digest, a
// space, an optional '*' and the file name, per line.
func ParseChecksums(text string) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		sum, name, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if !ok {
			continue
		}
		name = strings.TrimPrefix(strings.TrimSpace(name), "*")
		if name != "" && len(sum) == sha256.Size*2 {
			out[name] = strings.ToLower(sum)
		}
	}
	return out
}

// VerifyChecksum checks that data is the file name according to sums.
func VerifyChecksum(sums map[string]string, name string, data []byte) error {
	want, ok := sums[name]
	if !ok {
		return fmt.Errorf("checksums.txt has no entry for %s", name)
	}
	if got := SHA256Hex(data); got != want {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", name, got, want)
	}
	return nil
}

// ExtractBinary returns the telepane executable from a .tar.gz release
// archive. It refuses an executable larger than limit bytes.
func ExtractBinary(archive []byte, limit int64) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("not a gzip archive: %w", err)
	}
	defer func() { _ = zr.Close() }()
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("archive has no %s file", BinaryName)
		}
		if err != nil {
			return nil, fmt.Errorf("reading archive: %w", err)
		}
		if h.Typeflag != tar.TypeReg || filepath.Base(h.Name) != BinaryName {
			continue
		}
		if h.Size > limit {
			return nil, fmt.Errorf("%s in the archive is %d bytes, over the limit of %d", BinaryName, h.Size, limit)
		}
		data, err := io.ReadAll(io.LimitReader(tr, limit+1))
		if err != nil {
			return nil, fmt.Errorf("reading archive: %w", err)
		}
		if int64(len(data)) > limit {
			return nil, fmt.Errorf("%s in the archive is over the limit of %d bytes", BinaryName, limit)
		}
		return data, nil
	}
}

// CheckPlatform reports an error unless the executable at path is built for
// goos/goarch, judging by its ELF or Mach-O header.
func CheckPlatform(path, goos, goarch string) error {
	gotOS, gotArch, err := Platform(path)
	if err != nil {
		return err
	}
	if gotOS != goos || gotArch != goarch {
		return fmt.Errorf("binary is for %s/%s, this host is %s/%s", gotOS, gotArch, goos, goarch)
	}
	return nil
}

// CheckPlatformBytes is CheckPlatform for an executable held in memory.
func CheckPlatformBytes(data []byte, goos, goarch string) error {
	gotOS, gotArch, err := platformOf(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if gotOS != goos || gotArch != goarch {
		return fmt.Errorf("binary is for %s/%s, this host is %s/%s", gotOS, gotArch, goos, goarch)
	}
	return nil
}

// Platform returns the GOOS and GOARCH an executable was built for.
func Platform(path string) (goos, goarch string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	return platformOf(f)
}

func platformOf(r io.ReaderAt) (string, string, error) {
	if f, err := elf.NewFile(r); err == nil {
		defer func() { _ = f.Close() }()
		switch f.Machine {
		case elf.EM_X86_64:
			return "linux", "amd64", nil
		case elf.EM_AARCH64:
			return "linux", "arm64", nil
		}
		return "", "", fmt.Errorf("ELF binary for unsupported machine %s", f.Machine)
	}
	if f, err := macho.NewFile(r); err == nil {
		defer func() { _ = f.Close() }()
		switch f.Cpu {
		case macho.CpuAmd64:
			return "darwin", "amd64", nil
		case macho.CpuArm64:
			return "darwin", "arm64", nil
		}
		return "", "", fmt.Errorf("Mach-O binary for unsupported cpu %s", f.Cpu)
	}
	return "", "", errors.New("not an ELF or Mach-O executable")
}

// Resolve returns the real path of the executable at path, following
// symlinks, so that a link such as ~/.local/bin/telepane is not replaced by a
// regular file while its target stays old.
func Resolve(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

// TempIn creates an empty file next to dest, on the same file system so that a
// rename over dest is atomic.
func TempIn(dest string) (*os.File, error) {
	return os.CreateTemp(filepath.Dir(dest), "."+filepath.Base(dest)+".new-*")
}

// Replace writes data over the executable dest atomically. See Swap.
func Replace(dest string, data []byte) error {
	tmp, err := TempIn(dest)
	if err != nil {
		return fmt.Errorf("cannot write next to %s: %w", dest, err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := finish(tmp)
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(name)
		return err
	}
	return Swap(name, dest)
}

// finish flushes f to disk and closes it.
func finish(f *os.File) error {
	serr := f.Sync()
	return errors.Join(serr, f.Close())
}

// Swap makes the finished file src the executable dest, keeping what dest was
// as dest+".old". src must be on the same file system as dest and is consumed:
// on success it is gone, on failure it is removed and dest is untouched.
func Swap(src, dest string) error {
	if err := os.Chmod(src, 0o755); err != nil {
		_ = os.Remove(src)
		return err
	}
	old := dest + ".old"
	if _, err := os.Stat(dest); err == nil {
		// Create the backup at a temp name first and rename it over old so an
		// existing backup is never removed before the new one succeeds.
		tmpOld, err := backupNextTo(dest)
		if err != nil {
			_ = os.Remove(src)
			return fmt.Errorf("keeping the previous binary: %w", err)
		}
		if err := os.Rename(tmpOld, old); err != nil {
			_ = os.Remove(tmpOld)
			_ = os.Remove(src)
			return fmt.Errorf("keeping the previous binary: %w", err)
		}
	}
	if err := os.Rename(src, dest); err != nil {
		_ = os.Remove(src)
		return err
	}
	syncDir(filepath.Dir(dest))
	return nil
}

// backupNextTo hard-links (or copies) dest to a new temporary file in the same
// directory and returns its path.
func backupNextTo(dest string) (string, error) {
	f, err := TempIn(dest)
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	_ = f.Close()
	_ = os.Remove(tmp)
	if err := os.Link(dest, tmp); err == nil {
		return tmp, nil
	}
	if err := copyFile(dest, tmp); err != nil {
		return "", err
	}
	return tmp, nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(to)
		return err
	}
	return finish(out)
}

// syncDir makes the rename durable. It is best effort: not every file system
// lets a directory be synced.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
