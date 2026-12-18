package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
)

func TestShellCompletions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.EnvRuntimeDir, dir)
	cache := &fleet.Cache{Dir: dir}
	if err := cache.WriteHost(&fleet.HostFile{
		Host:      "duvel",
		Connected: true,
		Panes: []fleet.PaneJSON{
			{ID: "%12", Session: "work", Window: "api", Command: "claude", Title: "fix auth"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteHost(&fleet.HostFile{Host: "mac2", Connected: false}); err != nil {
		t.Fatal(err)
	}

	got, d := completeTargets(nil, nil, "du")
	if d != cobra.ShellCompDirectiveNoFileComp || len(got) != 1 || !strings.HasPrefix(got[0], "duvel:%12\t") {
		t.Fatalf("completeTargets(du) = %q, %v", got, d)
	}
	if got, _ := completeTargets(nil, []string{"duvel:%12"}, ""); len(got) != 0 {
		t.Fatalf("second positional arg offered %q", got)
	}

	hosts, _ := completeHosts(false)(nil, nil, "du")
	if len(hosts) != 1 || !strings.HasPrefix(hosts[0], "duvel\t") {
		t.Fatalf("completeHosts(du) = %q", hosts)
	}
}

func TestLsQuietAndCaseInsensitiveHost(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.EnvRuntimeDir, dir)
	cache := &fleet.Cache{Dir: dir}
	if err := cache.WriteHost(&fleet.HostFile{
		Host:      "duvel",
		Connected: true,
		Panes: []fleet.PaneJSON{
			{ID: "%3", Session: "s", Window: "w", Command: "sh"},
			{ID: "%9", Session: "s", Window: "w2", Command: "vim"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd := NewRoot()
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"ls", "--host", "DUVEL", "-q"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if want := "duvel:%3\nduvel:%9\n"; out.String() != want {
		t.Fatalf("ls -q = %q, want %q", out.String(), want)
	}
}

func TestOpenForwardsReadOnlyAndScrollback(t *testing.T) {
	f := newFixture(t)
	win := mustRun(t, "open", "--print", "--read-only", "--scrollback", "500", "--addr", f.addr, "remotebox:%12")
	f.local.WaitForText(win, "STUB")
	got := f.local.CaptureText(win)
	for _, flag := range []string{"[--read-only]", "[--scrollback]", "[500]"} {
		if !strings.Contains(got, flag) {
			t.Errorf("open did not forward %q to attach:\n%s", flag, got)
		}
	}
}
