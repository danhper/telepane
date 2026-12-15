//go:build !linux

package bench

import "os"

// ptyRaw cannot inspect the terminal here; the benchmark only runs on Linux.
func ptyRaw(*os.File) bool { return true }
