package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxtest"
)

func TestAttachRejectsMissingPane(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.startAgent(vw, vh)
	d := startDaemon(t, p.remote, freePort(t), "")
	v := p.startViewer(d, "%99", 80, 24)
	p.local.WaitForText(v.pane, "VIEWER-EXIT=1")
	out := p.local.CaptureText(v.pane)
	if !strings.Contains(out, "no such pane %99") {
		t.Fatalf("the daemon's reason is not shown:\n%s", out)
	}
}

func TestAttachNeedsATerminal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cmd := exec.Command(telepaneBin, "attach", "--addr", "127.0.0.1:1", "%0")
	cmd.Env = append(os.Environ(), baseEnv(filepath.Join(dir, "none.toml"), filepath.Join(dir, "rt"))...)
	cmd.Stdin = strings.NewReader("")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err == nil {
		t.Fatalf("attach with a pipe as stdin succeeded:\n%s", out.String())
	}
	if _, ok := err.(*exec.ExitError); !ok || !strings.Contains(out.String(), "not a terminal") {
		t.Fatalf("err = %v, output:\n%s", err, out.String())
	}
}

type lsOut struct {
	Hosts []struct {
		Host      string `json:"host"`
		Local     bool   `json:"local"`
		Connected bool   `json:"connected"`
		Panes     []struct {
			Ref     string `json:"ref"`
			ID      string `json:"id"`
			Session string `json:"session"`
		} `json:"panes"`
	} `json:"hosts"`
}

// runLs runs `telepane ls --json` with the daemon's config and runtime dir.
func runLs(t *testing.T, d *daemon) lsOut {
	t.Helper()
	cmd := exec.Command(telepaneBin, "ls", "--json")
	cmd.Env = append(os.Environ(), baseEnv(d.cfg, d.rt)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("telepane ls: %v\n%s", err, out)
	}
	var doc lsOut
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("telepane ls output: %v\n%s", err, out)
	}
	return doc
}

// hasPane reports whether the peer host listed by ls shows a pane of session.
func (o lsOut) hasPane(local bool, session string) bool {
	for _, h := range o.Hosts {
		if h.Local != local || (!local && !h.Connected) {
			continue
		}
		for _, p := range h.Panes {
			if p.Session == session {
				return true
			}
		}
	}
	return false
}

func TestFleet(t *testing.T) {
	t.Parallel()
	a, b := tmuxtest.Start(t), tmuxtest.Start(t)
	pa, pb := freePort(t), freePort(t)
	cfg := func(s *tmuxtest.Server, peerPort int) string {
		return "[tmux]\nsocket_path = " + strconv.Quote(s.Target.SocketPath) + "\n" +
			"[peers]\ndiscover = false\nhosts = [" + strconv.Quote("127.0.0.1:"+strconv.Itoa(peerPort)) + "]\n"
	}
	da := startDaemon(t, a, pa, cfg(a, pb))
	_ = startDaemon(t, b, pb, cfg(b, pa))

	a.NewSession("alpha", 80, 24, "sleep 600")
	b.NewSession("beta", 80, 24, "sleep 600")
	tmuxtest.Eventually(t, "ls on A to list B's panes", func() bool {
		doc := runLs(t, da)
		return doc.hasPane(true, "alpha") && doc.hasPane(false, "beta")
	})

	b.NewSession("gamma", 80, 24, "sleep 600")
	start := time.Now()
	tmuxtest.Eventually(t, "a new session on B to appear in A's ls", func() bool {
		return runLs(t, da).hasPane(false, "gamma")
	})
	t.Logf("new session visible after %v", time.Since(start).Round(time.Millisecond))
}
