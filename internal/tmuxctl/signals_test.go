package tmuxctl_test

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

// The control client finds OSC 52 and bells in the raw output of the pane it
// watches, whatever the server's set-clipboard says, also when the sequence
// is far longer than one %output line.
func TestSignalsFromOutput(t *testing.T) {
	s := tmuxtest.Start(t)
	s.Run("set-option", "-s", "set-clipboard", "off")
	big := bytes.Repeat([]byte("0123456789abcdef\n"), 20000) // 340 kB
	script := []byte("\x1b]2;title\x07" +
		"\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello\\world")) + "\x07" +
		"bell:\x07" +
		"\x1b]52;c;" + base64.StdEncoding.EncodeToString(big) + "\x1b\\")
	file := filepath.Join(t.TempDir(), "out")
	if err := os.WriteFile(file, script, 0o600); err != nil {
		t.Fatal(err)
	}
	pane := s.NewWindow("read x; cat " + file + "; sleep 600")
	other := s.NewWindow("read x; printf 'other\\007'; sleep 600")
	c := attach(t, s, "main")
	sigs := c.Signals(pane)
	if c.Signals(pane) != sigs {
		t.Fatal("Signals returned another channel for the same pane")
	}
	s.Run("send-keys", "-t", other, "Enter")
	s.Run("send-keys", "-t", pane, "Enter")

	var got []tmuxctl.Signal
	timeout := time.After(20 * time.Second)
	for len(got) < 3 {
		select {
		case sig := <-sigs:
			got = append(got, sig)
		case <-timeout:
			t.Fatalf("got %d signals, want 3", len(got))
		}
	}
	if got[0].Kind != tmuxctl.SignalClipboard || string(got[0].Data) != "hello\\world" {
		t.Fatalf("first signal = %v %q", got[0].Kind, got[0].Data)
	}
	if got[1].Kind != tmuxctl.SignalBell {
		t.Fatalf("second signal = %v, want a bell", got[1].Kind)
	}
	if got[2].Kind != tmuxctl.SignalClipboard || !bytes.Equal(got[2].Data, big) {
		t.Fatalf("third signal = %v with %d bytes, want the %d-byte clipboard", got[2].Kind, len(got[2].Data), len(big))
	}
	select {
	case sig := <-sigs:
		t.Fatalf("unexpected signal %v (the other pane's bell?)", sig.Kind)
	case <-time.After(200 * time.Millisecond):
	}
	// The control client is still in step.
	if out := run(t, c, "display-message -p ok"); out[0] != "ok" {
		t.Fatalf("got %q", out)
	}
}
