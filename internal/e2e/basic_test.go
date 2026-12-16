package e2e

import (
	"strings"
	"testing"
)

const vw, vh = 100, 30

// attached starts an agent on the remote, a daemon and a viewer, and waits
// until the local pane mirrors the remote one.
func attached(t *testing.T, flags ...string) (p *pair, d *daemon, rp string, v *viewer) {
	t.Helper()
	p = newPair(t)
	rp = p.startAgent(vw, vh, flags...)
	d = startDaemon(t, p.remote, freePort(t), "")
	v = p.startViewer(d, rp, vw, vh)
	p.eventuallyEqual(rp, v.pane)
	return p, d, rp, v
}

func TestMirror(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	// A second and a half of generated, coloured text. The panes are compared
	// while it grows, which on a loaded machine only succeeds once it has
	// stopped, so it must not take a large part of the time allowed.
	rp := p.startAgent(vw, vh, "-rate", "2000", "-total", "3000", "-paste")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallyEqual(rp, v.pane)

	// Colours must really be there, not just text.
	rows := p.local.CaptureRows(v.pane)
	if !strings.Contains(rows[0], "\x1b[") || !strings.Contains(strings.Join(rows, ""), "38;5;") {
		t.Fatalf("local pane has no colours:\n%q", rows)
	}

	// Keep comparing while the transcript grows, then once it is complete.
	p.remote.WaitForText(rp, "gen=3000")
	p.eventuallyEqual(rp, v.pane)
	if !strings.Contains(p.local.CaptureText(v.pane), "gen=3000") {
		t.Fatalf("local pane is not up to date:\n%s", p.local.CaptureText(v.pane))
	}
}

func TestTyping(t *testing.T) {
	t.Parallel()
	p, _, rp, v := attached(t)
	typeLocal(p.local, v.pane, "hello wörld")
	p.remote.WaitForText(rp, "> hello wörld")
	p.local.WaitForText(v.pane, "> hello wörld")
	p.eventuallyEqual(rp, v.pane)

	p.local.Run("send-keys", "-t", v.pane, "Enter")
	p.remote.WaitForText(rp, "you: hello wörld")
	p.local.WaitForText(v.pane, "you: hello wörld")
	p.eventuallyEqual(rp, v.pane)
	if got := p.remote.Display(rp, "#{cursor_x}"); got != "2" {
		t.Fatalf("input box not empty after Enter: cursor_x = %s", got)
	}
}
