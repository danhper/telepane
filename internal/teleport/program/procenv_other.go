//go:build !linux && !darwin

package program

func processArgs(int) []string { return nil }

// ProcessEnv returns ErrNoProcessEnv on unsupported platforms.
func ProcessEnv(int) (map[string]string, error) {
	return nil, ErrNoProcessEnv
}
