// Package notify shows desktop notifications and decides on which machine of
// the fleet they appear. Agents raise notifications on the machine they run
// on, which is rarely the machine the user is sitting at.
package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Notification is what a Sender shows. Title already names the source host
// when that is not the machine showing it.
type Notification struct {
	Title, Body string
	// Host and Pane name the pane the notification is about; only a custom
	// command sees them.
	Host, Pane string
}

// Sender shows a notification on this machine.
type Sender interface {
	Send(ctx context.Context, n Notification) error
}

// ErrNoNotifier is returned when this machine has nothing to show a
// notification with.
var ErrNoNotifier = errors.New("no notifier: install notify-send, or set notify.command in the config")

// SystemSender shows notifications with the platform's tool, or with a
// configured command.
type SystemSender struct {
	// Command, when not empty, replaces the platform's notifier.
	Command []string

	// Replaceable by tests.
	goos     string
	lookPath func(string) (string, error)
	run      func(ctx context.Context, argv, env []string) error
}

// NewSystemSender returns a SystemSender that runs command when it is not
// empty.
func NewSystemSender(command []string) *SystemSender {
	return &SystemSender{Command: command, goos: runtime.GOOS, lookPath: exec.LookPath, run: runCommand}
}

// Available reports what Send would use, or ErrNoNotifier.
func (s *SystemSender) Available() (string, error) {
	argv, err := s.argv(Notification{})
	if err != nil {
		return "", err
	}
	return argv[0], nil
}

// Send shows n.
func (s *SystemSender) Send(ctx context.Context, n Notification) error {
	argv, err := s.argv(n)
	if err != nil {
		return err
	}
	env := []string{
		"TELEPANE_TITLE=" + n.Title, "TELEPANE_BODY=" + n.Body,
		"TELEPANE_HOST=" + n.Host, "TELEPANE_PANE=" + n.Pane,
	}
	return s.run(ctx, argv, env)
}

func (s *SystemSender) argv(n Notification) ([]string, error) {
	if len(s.Command) > 0 {
		r := strings.NewReplacer("{title}", n.Title, "{body}", n.Body, "{host}", n.Host, "{pane}", n.Pane)
		argv := make([]string, len(s.Command))
		for i, a := range s.Command {
			argv[i] = r.Replace(a)
		}
		return argv, nil
	}
	switch s.goos {
	case "darwin":
		return []string{"osascript", "-e", AppleScript(n.Title, n.Body)}, nil
	case "linux":
		bin, err := s.lookPath("notify-send")
		if err != nil {
			return nil, ErrNoNotifier
		}
		// "--" keeps a title that starts with a dash from being an option.
		return []string{bin, "-a", "telepane", "--", n.Title, n.Body}, nil
	}
	return nil, ErrNoNotifier
}

// AppleScript returns the script that shows a notification. The text is
// embedded as string literals, so it is escaped; no shell is involved.
func AppleScript(title, body string) string {
	return "display notification " + appleQuote(body) + " with title " + appleQuote(title)
}

func appleQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				b.WriteByte(' ')
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func runCommand(ctx context.Context, argv, env []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// A notifier that forked a child holding our pipes must not hold us.
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%s: %w: %s", argv[0], err, msg)
		}
		return fmt.Errorf("%s: %w", argv[0], err)
	}
	return nil
}
