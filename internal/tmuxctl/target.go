// Package tmuxctl talks to a tmux server: one-shot commands, a control-mode
// client, frame capture, input injection and window sizing.
package tmuxctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Minimum tmux version on a host. 3.8 has pane_private_modes and synchronized
// output, which frame capture relies on.
const (
	MinMajor = 3
	MinMinor = 8
)

// RequireSocketEnv, when set in the environment, makes a Target without an
// explicit socket panic. End-to-end tests set it for the binaries they spawn.
const RequireSocketEnv = "TELEPANE_REQUIRE_SOCKET"

// Target names a tmux server. The zero value is the user's default server.
type Target struct {
	// Binary is the tmux executable. Empty means "tmux" from PATH.
	Binary string
	// SocketName is passed as -L. SocketPath is passed as -S and wins.
	SocketName string
	SocketPath string
}

// Explicit reports whether the target names a socket instead of relying on
// tmux's default.
func (t Target) Explicit() bool {
	return t.SocketName != "" || t.SocketPath != ""
}

func (t Target) binary() string {
	if t.Binary != "" {
		return t.Binary
	}
	return "tmux"
}

// Args returns the full argument list for the tmux binary: the UTF-8 flag
// and socket flags followed by args.
func (t Target) Args(args ...string) []string {
	// -u makes tmux treat this client as UTF-8 whatever the locale is. A
	// service started by launchd has no locale set, and tmux then replaces
	// every byte outside printable ASCII in what it prints, which mangles
	// captured rows and the separators in list formats.
	out := make([]string, 0, len(args)+3)
	out = append(out, "-u")
	switch {
	case t.SocketPath != "":
		out = append(out, "-S", t.SocketPath)
	case t.SocketName != "":
		out = append(out, "-L", t.SocketName)
	}
	return append(out, args...)
}

// guard stops tests from reaching the developer's real tmux server, where a
// stray kill-server or resize would destroy live work.
func (t Target) guard() {
	if t.Explicit() {
		return
	}
	if testing.Testing() || os.Getenv(RequireSocketEnv) != "" {
		panic("tmuxctl: refusing to use the default tmux server from a test; get a server from tmuxtest.Start")
	}
}

// Command builds an exec.Cmd running tmux with args against the target. TMUX
// and TMUX_PANE are removed from its environment so that being started from
// inside tmux does not change which server or pane a command means.
func (t Target) Command(ctx context.Context, args ...string) *exec.Cmd {
	t.guard()
	cmd := exec.CommandContext(ctx, t.binary(), t.Args(args...)...)
	cmd.Env = cleanEnv(os.Environ())
	return cmd
}

func cleanEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Run executes one tmux command and returns its stdout without the trailing
// newline. A context without a deadline gets a 5 s timeout.
func (t Target) Run(ctx context.Context, args ...string) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	cmd := t.Command(ctx, args...)
	// The tmux client hands its stdout to the server, so when the server is
	// stuck the pipes stay open after the client is killed: do not wait for
	// them past ctx for longer than this.
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("tmux %s: %w (%s)", strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("tmux %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSuffix(stdout.String(), "\n"), nil
}

// Running reports whether the target's tmux server is up.
func (t Target) Running(ctx context.Context) bool {
	_, err := t.Run(ctx, "list-sessions", "-F", "#{session_id}")
	return err == nil
}

// Version is a parsed tmux version such as "3.8a" or "next-3.9".
type Version struct {
	Major, Minor int
	Raw          string
}

var versionRE = regexp.MustCompile(`(\d+)\.(\d+)`)

// ParseVersion parses the output of `tmux -V`.
func ParseVersion(s string) (Version, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "tmux "))
	m := versionRE.FindStringSubmatch(raw)
	if m == nil {
		return Version{}, fmt.Errorf("tmuxctl: cannot parse tmux version %q", s)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return Version{Major: major, Minor: minor, Raw: raw}, nil
}

// AtLeast reports whether v is major.minor or newer.
func (v Version) AtLeast(major, minor int) bool {
	return v.Major > major || (v.Major == major && v.Minor >= minor)
}

// Supported reports whether v meets the minimum host version.
func (v Version) Supported() bool {
	return v.AtLeast(MinMajor, MinMinor)
}

func (v Version) String() string { return v.Raw }

// ErrNoTmux is returned when the tmux binary cannot be found.
var ErrNoTmux = errors.New("tmuxctl: tmux not found")

// Version returns the version of the target's tmux binary. It does not need a
// running server.
func (t Target) Version(ctx context.Context) (Version, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	out, err := exec.CommandContext(ctx, t.binary(), "-V").Output()
	if err != nil {
		var notFound *exec.Error
		if errors.As(err, &notFound) {
			return Version{}, ErrNoTmux
		}
		return Version{}, fmt.Errorf("tmux -V: %w", err)
	}
	return ParseVersion(string(out))
}
