package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
)

func TestParseTarget(t *testing.T) {
	tests := []struct {
		target   string
		haveAddr bool
		host     string
		pane     string
		ok       bool
	}{
		{"duvel:%12", false, "duvel", "%12", true},
		{"duvel:12", false, "duvel", "%12", true},
		{"duvel:%0", false, "duvel", "%0", true},
		{"duvel:12", true, "duvel", "%12", true},
		{"%12", true, "", "%12", true},
		{"12", true, "", "%12", true},
		{"%12", false, "", "", false},
		{"12", false, "", "", false},
		{"", true, "", "", false},
		{"duvel:", false, "", "", false},
		{":12", false, "", "", false},
		{"duvel:abc", false, "", "", false},
		{"duvel:%", false, "", "", false},
		{"duvel:%-1", false, "", "", false},
		{"duvel:%012", false, "", "", false},
		{"duvel", true, "", "", false},
		{"garbage", false, "", "", false},
	}
	for _, tt := range tests {
		host, pane, err := parseTarget(tt.target, tt.haveAddr)
		if (err == nil) != tt.ok {
			t.Errorf("parseTarget(%q, %v): err = %v, want ok=%v", tt.target, tt.haveAddr, err, tt.ok)
			continue
		}
		if tt.ok && (host != tt.host || pane != tt.pane) {
			t.Errorf("parseTarget(%q, %v) = %q, %q; want %q, %q", tt.target, tt.haveAddr, host, pane, tt.host, tt.pane)
		}
	}
}

func TestResolveAddr(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.EnvRuntimeDir, dir)
	cache := &fleet.Cache{Dir: config.RuntimeDir()}
	if err := cache.WriteHost(&fleet.HostFile{Host: "duvel", Addr: "100.64.0.7:29808"}); err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteHost(&fleet.HostFile{Host: "noaddr"}); err != nil {
		t.Fatal(err)
	}
	rt := config.RuntimeDir()
	tests := []struct{ explicit, host, want string }{
		{"1.2.3.4:5", "duvel", "1.2.3.4:5"},
		{"", "duvel", "100.64.0.7:29808"},
		{"", "DUVEL", "100.64.0.7:29808"},
		{"", "other", "other:29808"},
		{"", "noaddr", "noaddr:29808"},
	}
	for _, tt := range tests {
		if got := resolveAddr(tt.explicit, tt.host, rt, 29808); got != tt.want {
			t.Errorf("resolveAddr(%q, %q) = %q, want %q", tt.explicit, tt.host, got, tt.want)
		}
	}
	empty := t.TempDir()
	if got := resolveAddr("", "x", empty, 1234); got != "x:1234" {
		t.Errorf("empty cache: %q", got)
	}
}

func TestAttachRefusesWithoutTerminal(t *testing.T) {
	t.Setenv(config.EnvRuntimeDir, t.TempDir())
	for name, in := range map[string]func(t *testing.T) *os.File{
		"file": func(t *testing.T) *os.File {
			f, err := os.CreateTemp(t.TempDir(), "in")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			return f
		},
		"pipe": func(t *testing.T) *os.File {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { r.Close(); w.Close() })
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := NewRoot()
			cmd.SetIn(in(t))
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"attach", "duvel:%12"})
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "not a terminal") {
				t.Fatalf("err = %v, want a not-a-terminal refusal", err)
			}
		})
	}
}
