package e2e

import (
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tmuxtest"
)

// A program in the remote pane copies with OSC 52 and rings the bell. The
// copy lands in the local tmux's buffer, as the viewer runs in tmux, and the
// bell reaches the local pane. The viewer is set to use tmux only, so the
// test never touches the system clipboard; image paste is off for the same
// reason.
func TestClipboardAndBell(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.remote.Run("set-option", "-s", "set-clipboard", "off")
	p.local.Run("set-hook", "-g", "alert-bell", "set-option -g @bells rang")
	rp := p.remote.NewSession(uniq("copy"), 60, 10,
		`printf 'ready\n'; read x; printf 'copied\033]52;c;aGVsbG8gZnJvbSB0aGUgcmVtb3Rl\007 '; sleep 1; printf 'ring\007'; sleep 600`)
	p.remote.WaitForText(rp, "ready")
	d := startDaemon(t, p.remote, freePort(t), "[viewer]\nclipboard = \"tmux\"\nimage_paste_keys = []\n")
	v := p.startViewer(d, rp, 60, 10)
	p.eventuallyEqual(rp, v.pane)
	if got, _ := p.local.TryRun("show-buffer"); got != "" {
		t.Fatalf("local buffer %q before the copy", got)
	}
	p.remote.Run("send-keys", "-t", rp, "Enter")
	tmuxtest.Eventually(t, "the copy in the local tmux buffer", func() bool {
		got, err := p.local.TryRun("show-buffer")
		return err == nil && got == "hello from the remote"
	})
	tmuxtest.Eventually(t, "the bell in the local pane", func() bool {
		got, _ := p.local.TryRun("show-options", "-gv", "@bells")
		return strings.TrimSpace(got) == "rang"
	})
	p.local.WaitForText(v.pane, "ring")
}
