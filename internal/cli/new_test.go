package cli

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func (f *fixture) remotePanes() []string {
	out, _ := f.remote.TryRun("list-panes", "-a", "-F", "#{pane_id}")
	return strings.Fields(out)
}

func TestNewCreatesRemoteWindowAndOpensIt(t *testing.T) {
	f := newFixture(t)
	f.cacheHost(t, "remotebox") // the address comes from the cache
	dir := t.TempDir()
	localBefore := f.windowCount()

	out := mustRun(t, "new", "--host", "remotebox", "--dir", dir, "--name", "job",
		"--env", "TP_A=a b $HOME", "--env", "TP_B=",
		"--", "sh", "-c", `printf 'ENV=%s|%s|ARG=%s|PWD=%s\n' "$TP_A" "$TP_B" "$1" "$PWD"; sleep 600`, "_", `x "y" 'z'`)
	if !strings.HasPrefix(out, "remotebox:%") {
		t.Fatalf("printed %q, want remotebox:%%N", out)
	}
	pane := strings.TrimPrefix(out, "remotebox:")
	f.remote.WaitForText(pane, `ENV=a b $HOME||ARG=x "y" 'z'|`)
	if joined, _ := f.remote.TryRun("capture-pane", "-p", "-J", "-t", pane); !strings.Contains(joined, "PWD="+dir) {
		t.Errorf("remote pane shows %q, want PWD=%s", joined, dir)
	}
	if got := f.remote.Display(pane, "#{window_name}"); got != "job" {
		t.Errorf("remote window name %q", got)
	}

	// Opened locally, in focus.
	if got := f.windowCount(); got != localBefore+1 {
		t.Fatalf("local windows = %d, want %d", got, localBefore+1)
	}
	shown := f.shown()
	if len(shown) != 1 {
		t.Fatalf("shown = %v", shown)
	}
	for id, target := range shown {
		if target != out {
			t.Errorf("window shows %q, want %q", target, out)
		}
		if got := f.local.Display(id, "#{window_name}"); got != "job@remotebox" {
			t.Errorf("local window name %q", got)
		}
		if got := f.local.Display("main:", "#{window_id}"); got != id {
			t.Errorf("current window = %s, want %s", got, id)
		}
	}
}

func TestNewNoOpenAndSession(t *testing.T) {
	f := newFixture(t)
	f.remote.NewSession("work", 80, 24, "sleep 600")
	before := f.windowCount()
	out := mustRun(t, "new", "--host", "remotebox", "--addr", f.addr, "--no-open", "--session", "work")
	if f.windowCount() != before || len(f.shown()) != 0 {
		t.Error("--no-open opened a window")
	}
	if got := f.remote.Display(strings.TrimPrefix(out, "remotebox:"), "#{session_name}"); got != "work" {
		t.Errorf("session %q", got)
	}
}

func TestNewOutsideTmuxNeedsNoOpen(t *testing.T) {
	f := newFixture(t)
	t.Setenv("TMUX", "")
	n := len(f.remotePanes())
	if _, err := run(t, "new", "--host", "remotebox", "--addr", f.addr); err == nil || !strings.Contains(err.Error(), "--no-open") {
		t.Fatalf("err = %v", err)
	}
	if len(f.remotePanes()) != n {
		t.Error("a remote window was created before the failure")
	}
	if out := mustRun(t, "new", "--host", "remotebox", "--addr", f.addr, "--no-open"); !strings.HasPrefix(out, "remotebox:%") {
		t.Errorf("printed %q", out)
	}
}

func TestNewErrors(t *testing.T) {
	f := newFixture(t)
	n := len(f.remotePanes())
	file := t.TempDir() + "/file"
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"relative dir", []string{"--dir", "relative/path"}, "absolute"},
		{"missing dir", []string{"--dir", "/no/such/dir"}, "no such file"},
		{"file as dir", []string{"--dir", file}, "not a directory"},
		{"bad env", []string{"--env", "NOEQUALS"}, "K=V"},
		{"daemon rejects env name", []string{"--env", "A-B=1"}, "not a plain name"},
		{"missing session", []string{"--session", "nope"}, "does not exist"},
		{"stray argument", []string{"ls"}, "after --"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(t, append([]string{"new", "--host", "remotebox", "--addr", f.addr, "--no-open"}, tt.args...)...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
	if _, err := run(t, "new", "--addr", f.addr); err == nil || !strings.Contains(err.Error(), "--host") {
		t.Errorf("missing --host: %v", err)
	}
	if got := len(f.remotePanes()); got != n {
		t.Errorf("remote panes = %d, want %d", got, n)
	}
}

func TestNewUnreachableDaemon(t *testing.T) {
	newFixture(t)
	_, err := run(t, "new", "--host", "remotebox", "--addr", "127.0.0.1:1", "--no-open")
	if err == nil || !strings.Contains(err.Error(), "cannot reach the telepane daemon") {
		t.Fatalf("err = %v", err)
	}
}

func TestKillRemovesRemotePane(t *testing.T) {
	f := newFixture(t)
	f.cacheHost(t, "remotebox")
	pane := f.remote.NewWindow("sleep 600")
	mustRun(t, "kill", "remotebox:"+pane)
	f.remote.Eventually("pane to disappear", func() bool {
		return !slices.Contains(f.remotePanes(), pane)
	})

	// With --addr and a bare pane id.
	pane = f.remote.NewWindow("sleep 600")
	mustRun(t, "kill", "--addr", f.addr, pane)
	f.remote.Eventually("second pane to disappear", func() bool {
		return !strings.Contains(strings.Join(f.remotePanes(), " "), pane+" ") && len(f.remotePanes()) == 1
	})
}

func TestKillMissingPaneReportsDaemonError(t *testing.T) {
	f := newFixture(t)
	_, err := run(t, "kill", "--addr", f.addr, "remotebox:%9999")
	if err == nil || !strings.Contains(err.Error(), "can't find pane") {
		t.Fatalf("err = %v, want the daemon's tmux error", err)
	}
	if _, err := run(t, "kill", "remotebox:abc"); err == nil {
		t.Error("accepted a bad target")
	}
}

func TestCapturePrintsRemotePaneRows(t *testing.T) {
	f := newFixture(t)
	f.cacheHost(t, "remotebox")
	pane := f.remote.NewWindow(`printf 'alpha\nbeta\ngamma\n'; sleep 600`)
	f.remote.WaitForText(pane, "gamma")

	if out := mustRun(t, "capture", "remotebox:"+pane); out != "alpha\nbeta\ngamma" {
		t.Errorf("capture printed %q", out)
	}
	if out := mustRun(t, "capture", "--lines", "2", "--addr", f.addr, pane); out != "beta\ngamma" {
		t.Errorf("capture --lines 2 printed %q", out)
	}
	// A pane that shows nothing prints nothing and succeeds.
	blank := f.remote.NewWindow("sleep 600")
	if out := mustRun(t, "capture", "remotebox:"+blank); out != "" {
		t.Errorf("blank pane printed %q", out)
	}
}

func TestCaptureErrors(t *testing.T) {
	f := newFixture(t)
	if _, err := run(t, "capture", "--addr", f.addr, "remotebox:%9999"); err == nil || !strings.Contains(err.Error(), "%9999") {
		t.Errorf("missing pane: err = %v", err)
	}
	if _, err := run(t, "capture", "remotebox:abc"); err == nil {
		t.Error("accepted a bad target")
	}
	if _, err := run(t, "capture", "--lines", "-1", "--addr", f.addr, "remotebox:%1"); err == nil {
		t.Error("accepted negative --lines")
	}
}
