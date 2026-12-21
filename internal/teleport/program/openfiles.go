package program

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var errAlreadyOpen = errors.New("already open here")

// CodexOpen reports whether another writer holds the thread. The shared
// app server can keep the writer for a minute after the TUI disconnects.
func CodexOpen(dir, id string) (bool, error) {
	unlock, err := lockConversation(filepath.Join(dir, "thread-writer-locks"), id, "Codex")
	if errors.Is(err, errAlreadyOpen) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	unlock()
	return false, nil
}

// A failed finish can leave both copies running. Agent lock files survive
// exit but their flocks do not. Never replace a live writer's file or WAL.
func lockConversation(dir, id, agent string) (unlock func(), err error) {
	lock, err := os.OpenFile(filepath.Join(dir, id+".lock"), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s conversation %s is %w: close it before retrying", agent, id, errAlreadyOpen)
		}
		return nil, fmt.Errorf("lock %s conversation: %w", agent, err)
	}
	return func() { lock.Close() }, nil
}

func activeClaudePID(dir, id string) int {
	entries, _ := os.ReadDir(filepath.Join(dir, "sessions"))
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		pid, err := strconv.Atoi(name)
		if !ok || err != nil || pid <= 1 || !claudeHasSession(dir, pid, id) {
			continue
		}
		// An unclean exit can leave a record behind, even after PID reuse.
		if k, _ := classify(strings.Join(processArgs(pid), " ")); k == KindClaude {
			return pid
		}
	}
	return 0
}

func claudeHasSession(dir string, pid int, id string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json"))
	var record struct {
		Session string `json:"sessionId"`
	}
	return err == nil && json.Unmarshal(raw, &record) == nil && ValidSessionID(record.Session) && (id == "" || record.Session == id)
}

// SessionOpen reports whether an agent has opened the imported session.
// The command line is not evidence: an agent can still be at a trust prompt
// or about to report a missing session.
func SessionOpen(ctx context.Context, kind Kind, pid int, configDir, id string) bool {
	switch kind {
	case KindClaude:
		return claudeHasSession(configDir, pid, id)
	case KindAgy:
		files, err := OpenFiles(ctx, pid)
		if err != nil {
			return false
		}
		session, dir, err := agyIDFromOpenFiles(configDir, files)
		return err == nil && session == id && evalOrClean(dir) == evalOrClean(configDir)
	case KindCodex:
		// With the shared server the TUI never holds the rollout itself.
		daemon := readPIDFile(filepath.Join(configDir, "app-server-daemon", "daemon.pid"))
		for _, owner := range []int{pid, daemon} {
			files, _ := OpenFiles(ctx, owner)
			for _, path := range files {
				if codexRolloutID(path) != id {
					continue
				}
				if _, err := relUnder(filepath.Join(configDir, "sessions"), path); err == nil {
					return true
				}
			}
		}
	}
	return false
}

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
		if strings.HasSuffix(target, " (deleted)") {
			continue // the agent hasn't opened the replacement at that path
		}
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
