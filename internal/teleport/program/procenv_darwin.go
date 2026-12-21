//go:build darwin

package program

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// ProcessEnv returns the environment of process pid on macOS using
// kern.procargs2. Works for the current user's non-SIP processes (such as
// claude, codex, and antigravity).
func ProcessEnv(pid int) (map[string]string, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid pid %d", pid)
	}
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	_, env, err := parseProcArgs2(raw)
	return env, err
}

func processArgs(pid int) []string {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil
	}
	args, _, _ := parseProcArgs2(raw)
	return args
}
