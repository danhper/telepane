package fleet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

func paneByID(panes []wire.Pane, id string) (wire.Pane, bool) {
	for _, p := range panes {
		if p.ID == id {
			return p, true
		}
	}
	return wire.Pane{}, false
}

func TestListPanes(t *testing.T) {
	srv := tmuxtest.Start(t)
	ctx := context.Background()

	// exec, so the pane command is sleep whatever /bin/sh is: dash does not
	// exec the last command of a script and would show up as "sh".
	w1 := srv.NewWindow("exec sleep 86400")
	srv.Run("rename-window", "-t", w1, "build")
	split := srv.Run("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", w1, "sleep 86400")
	srv.Run("set-option", "-p", "-t", w1, "@pane_role", "sidebar")
	alt := srv.NewWindow("printf '\\033[?1049h'; sleep 86400")
	srv.Eventually("alt screen", func() bool { return srv.Display(alt, "#{alternate_on}") == "1" })
	other := srv.NewSession("other", 100, 30, "sleep 86400")

	panes, err := ListPanes(ctx, srv.Target, []string{"@pane_role", "@unset"})
	if err != nil {
		t.Fatal(err)
	}
	if len(panes) != 5 { // main:0, w1, split, alt, other
		t.Fatalf("got %d panes: %+v", len(panes), panes)
	}
	p, ok := paneByID(panes, w1)
	if !ok {
		t.Fatal("window pane missing")
	}
	if p.Session != "main" || p.Window != "build" || p.Command != "sleep" || p.Cols != 80 || p.Rows == 0 {
		t.Errorf("pane = %+v", p)
	}
	if p.SessionID == "" || p.WindowID == "" || p.PID == 0 || p.Activity == 0 || p.Path == "" {
		t.Errorf("fields not filled: %+v", p)
	}
	if p.Options["@pane_role"] != "sidebar" {
		t.Errorf("options = %v", p.Options)
	}
	if _, ok := p.Options["@unset"]; ok {
		t.Errorf("empty option included: %v", p.Options)
	}
	sp, _ := paneByID(panes, split)
	if sp.Index != 1 || sp.Options != nil || sp.WindowID != p.WindowID {
		t.Errorf("split = %+v", sp)
	}
	if ap, _ := paneByID(panes, alt); !ap.Alt {
		t.Errorf("alt pane not flagged: %+v", ap)
	}
	if op, _ := paneByID(panes, other); op.Session != "other" || op.Cols != 100 {
		t.Errorf("other = %+v", op)
	}
}

func TestListPanesLinkedWindowOnce(t *testing.T) {
	srv := tmuxtest.Start(t)
	w := srv.NewWindow("sleep 86400")
	srv.NewSession("zzz", 80, 24, "sleep 86400")
	srv.Run("link-window", "-d", "-s", w, "-t", "zzz:")
	// Without an attached client both listings are unattached and the first
	// (session "main") wins.
	panes, err := ListPanes(context.Background(), srv.Target, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range panes {
		if p.ID == w {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("pane listed %d times", n)
	}

	// With a client attached to the other session, that session is preferred.
	srv.AttachClient("zzz", 80, 24)
	panes, err = ListPanes(context.Background(), srv.Target, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := paneByID(panes, w)
	if p.Session != "zzz" || p.SessionAttached == 0 {
		t.Errorf("preferred session = %q attached=%d", p.Session, p.SessionAttached)
	}
}

func TestListPanesNoServer(t *testing.T) {
	if _, err := (tmuxctl.Target{}).Version(context.Background()); err != nil {
		t.Skip("tmux not available")
	}
	dir, err := os.MkdirTemp("/tmp", "tp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	// A socket path where no server ever ran; not the default server.
	target := tmuxctl.Target{SocketPath: filepath.Join(dir, "none")}
	panes, err := ListPanes(context.Background(), target, nil)
	if !errors.Is(err, ErrNoServer) || panes != nil {
		t.Fatalf("got %v, %v", panes, err)
	}
}

func TestParsePanesSkipsMalformed(t *testing.T) {
	if got := parsePanes("garbage\n\n", nil); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}
