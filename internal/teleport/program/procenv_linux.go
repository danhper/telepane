//go:build linux

package program

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// ProcessEnv returns the environment of process pid by reading
// /proc/<pid>/environ.
func ProcessEnv(pid int) (map[string]string, error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return nil, err
	}
	env := make(map[string]string)
	for _, kv := range bytes.Split(data, []byte{0}) {
		if k, v, ok := strings.Cut(string(kv), "="); ok && k != "" {
			env[k] = v
		}
	}
	return env, nil
}
