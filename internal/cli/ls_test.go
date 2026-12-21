package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/server"
	"github.com/danhper/telepane/internal/tmuxtest"
)

func runCLI(t *testing.T, args ...string) string {
	t.Helper()
	var out, errb bytes.Buffer
	root := NewRoot()
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("telepane %v: %v\n%s", args, err, errb.String())
	}
	return out.String()
}

// setup points the CLI at a tmux test server and a populated cache.
func setup(t *testing.T) (*tmuxtest.Server, string) {
	t.Helper()
	srv := tmuxtest.Start(t)
	rt := t.TempDir()
	t.Setenv("TELEPANE_RUNTIME_DIR", rt)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[tmux]\nsocket_path = \""+srv.Target.SocketPath+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TELEPANE_CONFIG", cfgPath)
	fixed := time.Unix(1_800_000_000, 0)
	old := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = old })

	c := &fleet.Cache{Dir: rt}
	must := func(h *fleet.HostFile) {
		if err := c.WriteHost(h); err != nil {
			t.Fatal(err)
		}
	}
	home, _ := os.UserHomeDir()
	must(&fleet.HostFile{Host: "duvel", Addr: "100.64.0.9:29808", Connected: true, LastSeen: fixed.Unix(), Version: "v1", TmuxVersion: "3.8", TmuxRunning: true,
		Panes: []fleet.PaneJSON{{ID: "%12", Session: "work", Window: "editor", WindowIndex: 2, Command: "vim", Title: "notes", Path: filepath.Join(home, "src")}}})
	must(&fleet.HostFile{Host: "orval", Addr: "100.64.0.8:29808", Connected: false, Error: "connection refused", LastSeen: fixed.Add(-5 * time.Minute).Unix(), Version: "v1", TmuxVersion: "3.8",
		Panes: []fleet.PaneJSON{{ID: "%3", Session: "s", Window: "w", Command: "sh", Path: "/var"}}})
	return srv, home
}

func TestLsTable(t *testing.T) {
	srv, _ := setup(t)
	pane := srv.NewWindow("sleep 600")
	out := runCLI(t, "ls")
	local := server.ShortHostname()
	for _, want := range []string{"HOST", "PANE", "SESSION", "WINDOW", "COMMAND", "TITLE", "PATH",
		local + ":" + pane, "duvel:%12", "~/src", "vim", "orval:%3",
		"note: orval is offline, last seen 5m ago (connection refused)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "note: duvel") {
		t.Errorf("connected host noted as offline:\n%s", out)
	}
	only := runCLI(t, "ls", "--host", "duvel")
	if strings.Contains(only, "orval") || strings.Contains(only, local+":") || !strings.Contains(only, "duvel:%12") {
		t.Errorf("--host output:\n%s", only)
	}
}

func TestLsJSON(t *testing.T) {
	srv, home := setup(t)
	pane := srv.NewWindow("sleep 600")
	var doc struct {
		Hosts []struct {
			Host      string `json:"host"`
			Local     bool   `json:"local"`
			Connected bool   `json:"connected"`
			LastSeen  int64  `json:"last_seen"`
			Error     string `json:"error"`
			Panes     []struct {
				Ref         string `json:"ref"`
				ID          string `json:"id"`
				Path        string `json:"path"`
				WindowIndex int    `json:"window_index"`
			} `json:"panes"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal([]byte(runCLI(t, "ls", "--json")), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Hosts) != 3 || !doc.Hosts[0].Local || doc.Hosts[0].Host != server.ShortHostname() {
		t.Fatalf("hosts = %+v", doc.Hosts)
	}
	found := false
	for _, p := range doc.Hosts[0].Panes {
		found = found || p.ID == pane && p.Ref == doc.Hosts[0].Host+":"+pane
	}
	if !found {
		t.Errorf("local panes lack %s: %+v", pane, doc.Hosts[0].Panes)
	}
	d := doc.Hosts[1]
	if d.Host != "duvel" || d.Panes[0].Ref != "duvel:%12" || d.Panes[0].WindowIndex != 2 || d.Panes[0].Path != filepath.Join(home, "src") {
		t.Errorf("duvel = %+v", d)
	}
	if o := doc.Hosts[2]; o.Connected || o.Error != "connection refused" || o.LastSeen != 1_800_000_000-300 {
		t.Errorf("orval = %+v", o)
	}
}

func TestLsNoTmuxServerAndUnknownHost(t *testing.T) {
	srv, _ := setup(t)
	srv.Run("kill-server")
	// kill-server can return while the server still accepts connections.
	// Wait until ls can observe the missing server.
	srv.Eventually("test server to stop", func() bool {
		_, err := fleet.ListPanes(t.Context(), srv.Target, nil)
		return errors.Is(err, fleet.ErrNoServer)
	})
	out := runCLI(t, "ls")
	if !strings.Contains(out, "duvel:%12") {
		t.Errorf("output:\n%s", out)
	}
	root := NewRoot()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"ls", "--host", "nope"})
	if err := root.Execute(); err == nil {
		t.Error("unknown host did not fail")
	}
}

func TestHosts(t *testing.T) {
	setup(t)
	out := runCLI(t, "hosts")
	for _, want := range []string{"duvel", "100.64.0.9:29808", "connected", "just now", "v1", "3.8", "orval", "offline (connection refused)", "5m ago"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	var doc struct {
		Hosts []hostsEntry `json:"hosts"`
	}
	if err := json.Unmarshal([]byte(runCLI(t, "hosts", "--json")), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Hosts) != 2 || doc.Hosts[0].Panes != 1 || doc.Hosts[1].Connected || doc.Hosts[1].Error != "connection refused" {
		t.Errorf("hosts = %+v", doc.Hosts)
	}
}

func TestHostsEmpty(t *testing.T) {
	t.Setenv("TELEPANE_RUNTIME_DIR", t.TempDir())
	if out := runCLI(t, "hosts"); !strings.Contains(out, "no hosts known") {
		t.Errorf("output: %q", out)
	}
	if out := strings.TrimSpace(runCLI(t, "hosts", "--json")); !strings.Contains(out, `"hosts": []`) {
		t.Errorf("output: %q", out)
	}
}
