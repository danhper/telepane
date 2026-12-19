//go:build !linux && !darwin

package program

// ProcessEnv returns ErrNoProcessEnv on unsupported platforms.
func ProcessEnv(int) (map[string]string, error) {
	return nil, ErrNoProcessEnv
}
