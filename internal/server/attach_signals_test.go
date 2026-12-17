package server

import (
	"testing"

	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

// What the program in the pane copies with OSC 52, and its bells, reach the
// viewer as events, also a read-only one.
func TestClipboardAndBellEvents(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		name := "interactive"
		if readOnly {
			name = "read-only"
		}
		t.Run(name, func(t *testing.T) {
			s := tmuxtest.Start(t)
			pane := s.NewWindow(`read x; printf 'copy\033]52;c;Y29waWVk\007 ring\007'; sleep 600`)
			v := attach(t, s, pane, 50, 12, readOnly)
			v.waitFrames(1)
			s.Run("send-keys", "-t", pane, "Enter")
			tmuxtest.Eventually(t, "clipboard and bell events", func() bool {
				return len(v.eventsOf(wire.EventClipboard)) == 1 && len(v.eventsOf(wire.EventBell)) == 1
			})
			if got := string(v.eventsOf(wire.EventClipboard)[0].Data); got != "copied" {
				t.Fatalf("clipboard event carries %q", got)
			}
		})
	}
}
