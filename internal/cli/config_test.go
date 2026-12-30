package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/config"
)

func TestConfigOutputAndMissingExplicitConfig(t *testing.T) {
	t.Cleanup(func() { configPath = "" })
	t.Setenv(config.EnvRuntimeDir, t.TempDir())
	t.Setenv(config.EnvConfig, filepath.Join(t.TempDir(), "absent.toml"))

	// Default / missing default config uses defaults and says so.
	var out bytes.Buffer
	cmd := NewRoot()
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"config"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"not found, using defaults", "clipboard:", "image paste:", "predict:      adaptive", "notify:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("default config output missing %q:\n%s", want, out.String())
		}
	}

	// Explicit --config that does not exist must fail.
	cmd = NewRoot()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--config", filepath.Join(t.TempDir(), "nope.toml"), "config"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("explicit missing --config succeeded")
	}

	// Loaded config shows all populated fields.
	cfgFile := filepath.Join(t.TempDir(), "config.toml")
	content := `
[peers]
allow_users = ["alice@example.com"]
allow_tags = ["tag:dev"]

[inventory]
options = ["@pane_role"]

[viewer]
clipboard = "tmux"
image_paste_keys = []
predict = "always"

[notify]
route = "all"
away_after = "5m"
command = ["my-notify", "{title}"]
`
	if err := os.WriteFile(cfgFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	cmd = NewRoot()
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--config", cfgFile, "config"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"(loaded)",
		"allow users:  alice@example.com",
		"allow tags:   tag:dev",
		"pane options: @pane_role",
		"clipboard:    tmux",
		"image paste:  off",
		"predict:      always",
		"notify:       route=all, away_after=5m",
		"notify cmd:   my-notify {title}",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("loaded config output missing %q:\n%s", want, out.String())
		}
	}
}

func TestParseLogLevel(t *testing.T) {
	for _, valid := range []string{"", "debug", "INFO", "warn", "warning", "error"} {
		if _, err := parseLogLevel(valid); err != nil {
			t.Errorf("parseLogLevel(%q) failed: %v", valid, err)
		}
	}
	if _, err := parseLogLevel("verbose"); err == nil {
		t.Error("parseLogLevel accepted bogus level")
	}
}
