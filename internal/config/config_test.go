package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

func write(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMissingFileGivesDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "absent.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen.Port != wire.DefaultPort || !cfg.Peers.Discover {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Target().Explicit() {
		t.Fatal("default config must select the default tmux server")
	}
	if cfg.Viewer.Scrollback != DefaultScrollback {
		t.Fatalf("default scrollback = %d, want %d", cfg.Viewer.Scrollback, DefaultScrollback)
	}
	if cfg.Viewer.Predict != PredictAdaptive {
		t.Fatalf("default predict = %q, want %q", cfg.Viewer.Predict, PredictAdaptive)
	}
}

func TestViewerScrollback(t *testing.T) {
	for content, want := range map[string]int{
		"[listen]\nport = 4000\n":         DefaultScrollback,
		"[viewer]\nscrollback = 0\n":      0,
		"[viewer]\nscrollback = 2500\n":   2500,
		"[viewer]\nscrollback = 100000\n": MaxScrollback,
	} {
		cfg, err := Load(write(t, content))
		if err != nil {
			t.Fatalf("%q: %v", content, err)
		}
		if cfg.Viewer.Scrollback != want {
			t.Errorf("%q: scrollback = %d, want %d", content, cfg.Viewer.Scrollback, want)
		}
	}
}

func TestLoad(t *testing.T) {
	t.Setenv("HOME", "/home/someone")
	t.Setenv("TP_TEST_DIR", "/run/x")
	cfg, err := Load(write(t, `
[listen]
port = 4000

[tmux]
socket_name = "work"

[peers]
discover = false
hosts = ["duvel", "box:4001"]

[inventory]
options = ["@pane_role"]

[[mirror]]
name = "tmux-agents"
path = "$TP_TEST_DIR/tmux-agents"
include = ["*/panes/*.json"]

[[mirror]]
name = "notes"
path = "~/notes"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen.Port != 4000 || cfg.Peers.Discover || len(cfg.Peers.Hosts) != 2 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if got := cfg.Target().SocketName; got != "work" {
		t.Fatalf("socket name = %q", got)
	}
	if cfg.Mirror[0].Path != "/run/x/tmux-agents" || cfg.Mirror[1].Path != "/home/someone/notes" {
		t.Fatalf("paths not expanded: %+v", cfg.Mirror)
	}
}

func TestLoadRejectsMistakes(t *testing.T) {
	cases := map[string]string{
		"unknown setting":          "[listen]\nprot = 1\n",
		"valid port":               "[listen]\nport = 70000\n",
		"without a port":           "[listen]\naddr = \"127.0.0.1:9999\"\n",
		"cannot both be set":       "[tmux]\nsocket_name = \"a\"\nsocket_path = \"/tmp/b\"\n",
		"invalid tmux option":      "[inventory]\noptions = [\"@bad}opt\"]\n",
		"invalid include pattern":  "[[mirror]]\nname = \"a\"\npath = \"/x\"\ninclude = [\"[unclosed\"]\n",
		"must look like":           "[peers]\nallow_tags = [\"dev\"]\n",
		"plain directory":          "[[mirror]]\nname = \"a/b\"\npath = \"/x\"\n",
		"defined twice":            "[[mirror]]\nname = \"a\"\npath = \"/x\"\n[[mirror]]\nname = \"a\"\npath = \"/y\"\n",
		"path is empty":            "[[mirror]]\nname = \"a\"\n",
		"viewer.scrollback -1":     "[viewer]\nscrollback = -1\n",
		"viewer.scrollback 100001": "[viewer]\nscrollback = 100001\n",
		"viewer.predict":           "[viewer]\npredict = \"sometimes\"\n",
	}
	for want, content := range cases {
		_, err := Load(write(t, content))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got error %v", want, err)
		}
	}
}

func TestPaths(t *testing.T) {
	t.Setenv(EnvConfig, "")
	t.Setenv(EnvRuntimeDir, "")
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1")
	if got := Path(); got != "/cfg/telepane/config.toml" {
		t.Errorf("Path = %q", got)
	}
	if got := RuntimeDir(); got != "/run/user/1/telepane" {
		t.Errorf("RuntimeDir = %q", got)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	// The fallback must not depend on TMPDIR.
	t.Setenv("TMPDIR", "/somewhere/else")
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skipf("no user cache dir: %v", err)
	}
	if got := RuntimeDir(); got != filepath.Join(cache, "telepane") {
		t.Errorf("RuntimeDir fallback = %q, want under %q", got, cache)
	}
	// With no cache dir either, the temp fallback applies.
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if got := RuntimeDir(); !strings.Contains(got, "telepane-") || !strings.HasPrefix(got, "/somewhere/else") {
		t.Errorf("RuntimeDir temp fallback = %q", got)
	}
	t.Setenv(EnvConfig, "/elsewhere.toml")
	t.Setenv(EnvRuntimeDir, "/rt")
	if Path() != "/elsewhere.toml" || RuntimeDir() != "/rt" {
		t.Error("environment overrides not honoured")
	}
}

func TestNotify(t *testing.T) {
	cfg, err := Load(write(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notify.Route != RouteActive || cfg.Notify.Away() != 10*time.Minute || len(cfg.Notify.Command) != 0 {
		t.Fatalf("defaults = %+v", cfg.Notify)
	}
	cfg, err = Load(write(t, "[notify]\nroute = \"all\"\naway_after = \"90s\"\ncommand = [\"x\", \"{title}\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notify.Route != RouteAll || cfg.Notify.Away() != 90*time.Second || len(cfg.Notify.Command) != 2 {
		t.Fatalf("notify = %+v", cfg.Notify)
	}
	for _, bad := range []string{
		"[notify]\nroute = \"everywhere\"\n",
		"[notify]\naway_after = \"soon\"\n",
		"[notify]\naway_after = \"-5m\"\n",
		"[notify]\ncommand = [\"\"]\n",
	} {
		if _, err := Load(write(t, bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestTeleportConfig(t *testing.T) {
	cfg, err := Load(write(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Teleport.DefaultHost != "" {
		t.Fatalf("default_host = %q, want empty", cfg.Teleport.DefaultHost)
	}
	cfg, err = Load(write(t, "[teleport]\ndefault_host = \"duvel\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Teleport.DefaultHost != "duvel" {
		t.Fatalf("default_host = %q, want duvel", cfg.Teleport.DefaultHost)
	}
	for _, bad := range []string{
		"[teleport]\ndefault_host = \"duvel:29808\"\n",
		"[teleport]\ndefault_host = \"duvel box\"\n",
		"[teleport]\ndefault_host = \"duvel\\n\"\n",
	} {
		if _, err := Load(write(t, bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
