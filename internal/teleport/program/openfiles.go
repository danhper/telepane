package program

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// OpenFiles returns the filesystem paths currently held open by process pid.
// On Linux it reads /proc/<pid>/fd directly; on macOS it shells out to lsof.
func OpenFiles(ctx context.Context, pid int) ([]string, error) {
	if pid <= 0 {
		return nil, nil
	}
	if runtime.GOOS == "linux" {
		return openFilesProc(pid)
	}
	return openFilesLsof(ctx, pid)
}

func openFilesProc(pid int) ([]string, error) {
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err != nil || !strings.HasPrefix(target, "/") {
			continue
		}
		target = strings.TrimSuffix(target, " (deleted)")
		if !seen[target] {
			seen[target] = true
			out = append(out, target)
		}
	}
	return out, nil
}

func openFilesLsof(ctx context.Context, pid int) ([]string, error) {
	bin := "/usr/sbin/lsof"
	if _, err := os.Stat(bin); err != nil {
		var lerr error
		bin, lerr = exec.LookPath("lsof")
		if lerr != nil {
			return nil, lerr
		}
	}
	cmd := exec.CommandContext(ctx, bin, "-n", "-P", "-F", "n", "-p", strconv.Itoa(pid))
	raw, err := cmd.Output()
	if err != nil && len(raw) == 0 {
		return nil, err
	}
	return parseLsofNames(string(raw)), nil
}

// parseLsofNames extracts file paths from `lsof -F n` output (lines prefixed
// with 'n').
func parseLsofNames(out string) []string {
	seen := map[string]bool{}
	var paths []string
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(line, "n/") {
			continue
		}
		p := line[1:]
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	return paths
}
