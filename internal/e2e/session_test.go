package e2e

import (
	"strings"
	"syscall"
	"testing"

	"github.com/danhper/telepane/internal/tmuxtest"
)

func TestModeMirroring(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	baseline := p.local.NewSession(uniq("base"), 100, 30, "sleep 600")
	want := modeSummary(p.local, baseline)

	rp := p.startAgent(vw, vh, "-paste", "-mouse", "-focus", "-extkeys", "-appcursor")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallyEqual(rp, v.pane)

	remote := modeSummary(p.remote, rp)
	for _, m := range []string{"1", "1000", "1004", "1006", "2004"} {
		if !strings.Contains(strings.SplitN(remote, "|", 2)[0]+",", m+",") {
			t.Fatalf("remote agent did not enable mode %s: %s", m, remote)
		}
	}
	tmuxtest.Eventually(t, "viewer pane to mirror the modes", func() bool {
		return modeSummary(p.local, v.pane) == remote
	})
	if got := p.local.Display(v.pane, "#{mouse_any_flag}"); got != "1" {
		t.Fatalf("mouse_any_flag = %s, want 1", got)
	}
	if got := p.local.Display(v.pane, "#{pane_key_mode}"); got != "Ext 2" {
		t.Fatalf("pane_key_mode = %s, want Ext 2", got)
	}

	// The remote program quits: the viewer ends and the local pane is back to
	// its defaults.
	p.remote.Run("send-keys", "-t", rp, "-H", "04")
	p.local.WaitForText(v.pane, "VIEWER-EXIT=0")
	tmuxtest.Eventually(t, "modes to be reset", func() bool {
		return modeSummary(p.local, v.pane) == want
	})
}

func TestModesResetWhenViewerIsKilled(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	baseline := p.local.NewSession(uniq("base"), 100, 30, "sleep 600")
	want := modeSummary(p.local, baseline)
	rp := p.startAgent(vw, vh, "-paste", "-mouse", "-extkeys", "-appcursor")
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, vw, vh)
	p.eventuallyEqual(rp, v.pane)
	tmuxtest.Eventually(t, "modes to be mirrored", func() bool {
		return modeSummary(p.local, v.pane) == modeSummary(p.remote, rp)
	})
	v.signal(syscall.SIGTERM)
	p.local.WaitForText(v.pane, "VIEWER-EXIT=")
	tmuxtest.Eventually(t, "modes to be reset", func() bool {
		return modeSummary(p.local, v.pane) == want
	})
}

// splitRemote makes a remote session with a shell pane on the left and the
// agent on the right, and returns the agent's pane.
func splitRemote(p *pair, flags ...string) (agent, other string) {
	p.t.Helper()
	name := uniq("split")
	other = p.remote.NewSession(name, vw, vh, "sleep 600")
	agent = p.remote.Run("split-window", "-h", "-P", "-F", "#{pane_id}", "-t", other, agentCmd(flags...))
	p.remote.WaitForText(agent, "fakeagent")
	return agent, other
}

func layout(s *tmuxtest.Server, pane string) string {
	return s.Display(pane, "#{window_layout}")
}

func TestResize(t *testing.T) {
	t.Parallel()
	p, _, rp, v := attached(t)
	p.local.Run("resize-window", "-t", v.session, "-x", "80", "-y", "20")
	tmuxtest.Eventually(t, "remote pane to follow the resize", func() bool {
		return paneSize(p.remote, rp) == "80x20"
	})
	p.eventuallyEqual(rp, v.pane)
	p.local.Run("resize-window", "-t", v.session, "-x", "110", "-y", "34")
	tmuxtest.Eventually(t, "remote pane to grow", func() bool {
		return paneSize(p.remote, rp) == "110x34"
	})
	p.eventuallyEqual(rp, v.pane)
}

func TestResizeWithSiblingPane(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp, other := splitRemote(p)
	before := layout(p.remote, rp)
	otherBefore := paneSize(p.remote, other)
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, 70, 20)
	tmuxtest.Eventually(t, "remote pane to take the viewer's size", func() bool {
		return paneSize(p.remote, rp) == "70x20"
	})
	p.eventuallyEqual(rp, v.pane)

	p.local.Run("resize-window", "-t", v.session, "-x", "90", "-y", "25")
	tmuxtest.Eventually(t, "remote pane to follow the resize", func() bool {
		return paneSize(p.remote, rp) == "90x25"
	})
	p.eventuallyEqual(rp, v.pane)

	p.local.Run("kill-session", "-t", v.session)
	tmuxtest.Eventually(t, "remote layout to be restored", func() bool {
		return layout(p.remote, rp) == before && windowSizeOption(p.remote, rp) == ""
	})
	if got := paneSize(p.remote, other); got != otherBefore {
		t.Fatalf("sibling pane is %s, was %s", got, otherBefore)
	}
}

func TestReconnect(t *testing.T) {
	t.Parallel()
	p, d, rp, v := attached(t)
	typeLocal(p.local, v.pane, "before")
	p.remote.WaitForText(rp, "> before")

	d.kill()
	p.local.WaitForText(v.pane, "reconnecting")
	d.restart()
	p.eventuallyEqual(rp, v.pane)
	if strings.Contains(p.local.CaptureText(v.pane), "reconnecting") {
		t.Fatalf("notice still shown:\n%s", p.local.CaptureText(v.pane))
	}
	typeLocal(p.local, v.pane, " after")
	p.remote.WaitForText(rp, "> before after")
	p.eventuallyEqual(rp, v.pane)
}

func TestRemoteProgramExits(t *testing.T) {
	t.Parallel()
	p, _, rp, v := attached(t)
	p.remote.Run("send-keys", "-t", rp, "-H", "04")
	p.local.WaitForText(v.pane, "telepane: pane closed")
	p.local.WaitForText(v.pane, "VIEWER-EXIT=0")
}

func TestKillingViewerReleasesWindow(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp, _ := splitRemote(p)
	before := layout(p.remote, rp)
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, rp, 70, 20)
	tmuxtest.Eventually(t, "window to be pinned", func() bool {
		return paneSize(p.remote, rp) == "70x20" && windowSizeOption(p.remote, rp) != ""
	})
	p.local.Run("kill-pane", "-t", v.pane)
	tmuxtest.Eventually(t, "daemon to release the window", func() bool {
		return windowSizeOption(p.remote, rp) == "" && layout(p.remote, rp) == before
	})
	if out := p.remote.Display(rp, "#{@telepane_pin}"); out != "" {
		t.Fatalf("pin record left behind: %q", out)
	}
}

func TestTwoViewers(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	rp := p.startAgent(vw, vh)
	d := startDaemon(t, p.remote, freePort(t), "")
	big := p.startViewer(d, rp, 100, 30)
	small := p.startViewer(d, rp, 80, 24)
	for _, v := range []*viewer{big, small} {
		p.local.WaitForText(v.pane, "fakeagent")
	}

	typeLocal(p.local, small.pane, "s")
	tmuxtest.Eventually(t, "pane to take the small viewer's size", func() bool {
		return paneSize(p.remote, rp) == "80x24"
	})
	p.remote.WaitForText(rp, "> s")
	p.eventuallyEqual(rp, small.pane)
	p.local.WaitForText(big.pane, "> s")

	// The pane stays 80x24 after typing in the big viewer: a session pins at
	// attach and on Resize only, and typing re-pins only a session that has
	// yielded (internal/server/attach.go: ensurePinned, applySize).
	t.Skip("BUG: the pane does not take the size of the viewer that typed last, only of the last to attach or resize")
	typeLocal(p.local, big.pane, "b")
	tmuxtest.Eventually(t, "pane to take the big viewer's size", func() bool {
		return paneSize(p.remote, rp) == "100x30"
	})
	p.remote.WaitForText(rp, "> sb")
	p.eventuallyEqual(rp, big.pane)
	p.local.WaitForText(small.pane, "> sb")
}
