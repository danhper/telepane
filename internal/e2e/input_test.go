package e2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tmuxtest"
)

// inputStep is one thing typed into both local panes.
type inputStep struct {
	name string
	send func(s *tmuxtest.Server, pane string)
}

func keys(k ...string) func(*tmuxtest.Server, string) {
	return func(s *tmuxtest.Server, pane string) {
		s.Run(append([]string{"send-keys", "-t", pane}, k...)...)
	}
}

func literal(text string) func(*tmuxtest.Server, string) {
	return keys("-l", text)
}

func pasteText(text string) func(*tmuxtest.Server, string) {
	return func(s *tmuxtest.Server, pane string) {
		s.Run("set-buffer", "-b", "e2e", text)
		s.Run("paste-buffer", "-p", "-d", "-b", "e2e", "-t", pane)
	}
}

var inputSteps = []inputStep{
	{"plain text", literal("hello")},
	{"Enter", keys("Enter")},
	{"S-Enter", keys("S-Enter")},
	{"C-c", keys("C-c")},
	{"Up", keys("Up")},
	{"Down", keys("Down")},
	{"Left", keys("Left")},
	{"Right", keys("Right")},
	{"M-x", keys("M-x")},
	{"F5", keys("F5")},
	{"C-Left", keys("C-Left")},
	{"utf-8", literal("héllo wörld ✓ 日本語 🙂")},
	{"BSpace", keys("BSpace")},
	{"paste", pasteText("pasted line one\nline two with ünïcode")},
}

// TestInputFidelity runs the same fakeagent directly in a local pane and on
// the remote behind a viewer, types the same things into both, and requires
// that both received exactly the same bytes. That checks mode mirroring and
// byte transparency together.
func TestInputFidelity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		flags []string
	}{
		{"plain", nil},
		{"bracketed-paste", []string{"-paste"}},
		{"extended-keys", []string{"-extkeys"}},
		{"application-cursor", []string{"-appcursor"}},
		{"everything", []string{"-paste", "-extkeys", "-appcursor", "-focus", "-mouse"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := newPair(t)
			const cols, rows = 120, 30
			direct := p.directAgent(cols, rows, c.flags...)
			rp := p.startAgent(cols, rows, c.flags...)
			d := startDaemon(t, p.remote, freePort(t), "")
			v := p.startViewer(d, rp, cols, rows)
			p.eventuallyEqual(rp, v.pane)
			// The viewer must have mirrored the modes before keys are
			// interpreted by the local tmux.
			tmuxtest.Eventually(t, "viewer pane to mirror the modes", func() bool {
				return modeSummary(p.local, v.pane) == modeSummary(p.local, direct)
			})

			if slices.Contains(c.flags, "-focus") {
				// tmux reports focus-in to a remote pane that asked for focus
				// events when the daemon's control client attaches (see the
				// bug notes in the e2e report), so the direct pane gets the
				// same event by hand.
				p.local.Run("send-keys", "-t", direct, "-H", "1b", "5b", "49")
				tmuxtest.Eventually(t, "remote agent to see the attach focus-in", func() bool {
					return inputStatus(p.remote, rp) == inputStatus(p.local, direct)
				})
			}
			prev := inputStatus(p.local, direct)
			for _, st := range inputSteps {
				st.send(p.local, direct)
				st.send(p.local, v.pane)
				var want string
				tmuxtest.Eventually(t, st.name+": direct agent to receive it", func() bool {
					want = inputStatus(p.local, direct)
					return want != "" && want != prev
				})
				prev = want
				t.Logf("%-10s %s", st.name, want)
				var got string
				ok := pollFor(func() bool {
					got = inputStatus(p.remote, rp)
					return got == want
				})
				if !ok {
					t.Fatalf("%s: remote agent received different bytes\n direct: %s\n remote: %s", st.name, want, got)
				}
			}
		})
	}
}

// mirrored lists the DEC private modes the viewer copies onto its terminal.
var mirrored = map[string]bool{
	"1": true, "1000": true, "1002": true, "1003": true, "1004": true,
	"1005": true, "1006": true, "2004": true, "2031": true,
}

// modeSummary is what a pane's terminal has been told to do with input:
// mirrored private modes, key mode and mouse flag. Other modes (autowrap, the
// cursor) are the viewer's own business.
func modeSummary(s *tmuxtest.Server, pane string) string {
	var kept []string
	for m := range strings.SplitSeq(s.Display(pane, "#{pane_private_modes}"), ",") {
		if mirrored[m] {
			kept = append(kept, m)
		}
	}
	return strings.Join(kept, ",") + "|" + s.Display(pane, "#{pane_key_mode}|#{mouse_any_flag}")
}
