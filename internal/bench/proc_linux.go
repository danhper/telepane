package bench

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// procCPU is the CPU time process pid has used so far, user and system.
func procCPU(pid int) (time.Duration, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// The command name, field 2, is in brackets and may hold spaces; the
	// numbered fields resume after the last closing bracket with field 3.
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 13 {
		return 0, false
	}
	utime, err1 := strconv.ParseInt(f[11], 10, 64)
	stime, err2 := strconv.ParseInt(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	// Clock ticks are 10 ms: USER_HZ is 100 on every Linux architecture.
	return time.Duration(utime+stime) * 10 * time.Millisecond, true
}

// loopbackBytes is the number of bytes sent over the loopback device so far,
// with headers. Inside the benchmark's namespace that is the measured path's
// traffic in both directions and nothing else. It reads /proc/net/dev, which
// follows the caller's network namespace; /sys would show the namespace that
// mounted it.
func loopbackBytes() (uint64, bool) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, false
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != "lo" {
			continue
		}
		// Eight receive counters, then the transmit counters, bytes first.
		f := strings.Fields(rest)
		if len(f) < 9 {
			return 0, false
		}
		n, err := strconv.ParseUint(f[8], 10, 64)
		return n, err == nil
	}
	return 0, false
}
