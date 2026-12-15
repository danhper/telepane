//go:build !linux

package bench

import "time"

// procCPU and loopbackBytes read Linux's /proc and /sys; elsewhere the values
// are reported as unknown.
func procCPU(int) (time.Duration, bool) { return 0, false }

func loopbackBytes() (uint64, bool) { return 0, false }
