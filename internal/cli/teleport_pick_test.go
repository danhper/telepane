package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
)

func TestTeleportHostChoices(t *testing.T) {
	cached := []fleet.HostFile{
		{Host: "alpha", Addr: "10.0.0.1:29808", Connected: false},
		{Host: "bravo", Addr: "10.0.0.2:29808", Connected: true},
		{Host: "charlie", Addr: "10.0.0.3:29808", Connected: true},
	}

	t.Run("local source pins connected default first", func(t *testing.T) {
		got := teleportHostChoices("laptop", "10.0.0.9:29808", "laptop", "charlie", cached)
		want := []hostChoice{
			{Host: "charlie", Connected: true, Default: true},
			{Host: "bravo", Connected: true},
			{Host: "alpha", Connected: false},
		}
		assertChoicesEqual(t, got, want)
	})

	t.Run("local source pins offline default first", func(t *testing.T) {
		got := teleportHostChoices("laptop", "10.0.0.9:29808", "laptop", "alpha", cached)
		want := []hostChoice{
			{Host: "alpha", Connected: false, Default: true},
			{Host: "bravo", Connected: true},
			{Host: "charlie", Connected: true},
		}
		assertChoicesEqual(t, got, want)
	})

	t.Run("local source adds uncached default first", func(t *testing.T) {
		got := teleportHostChoices("laptop", "", "laptop", "duvel", cached)
		if len(got) != 4 || got[0].Host != "duvel" || !got[0].Default || !got[0].Connected {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("remote source equal to default pins local machine first", func(t *testing.T) {
		got := teleportHostChoices("bravo", "10.0.0.2:29808", "laptop", "bravo", cached)
		want := []hostChoice{
			{Host: "laptop", Local: true, Connected: true},
			{Host: "charlie", Connected: true},
			{Host: "alpha", Connected: false},
		}
		assertChoicesEqual(t, got, want)
	})

	t.Run("remote source with another default pins default above local", func(t *testing.T) {
		got := teleportHostChoices("bravo", "10.0.0.2:29808", "laptop", "charlie", cached)
		want := []hostChoice{
			{Host: "charlie", Connected: true, Default: true},
			{Host: "laptop", Local: true, Connected: true},
			{Host: "alpha", Connected: false},
		}
		assertChoicesEqual(t, got, want)
	})

	t.Run("excludes source matched by addr", func(t *testing.T) {
		got := teleportHostChoices("", "10.0.0.2:29808", "laptop", "", cached)
		for _, c := range got {
			if c.Host == "bravo" {
				t.Fatalf("source host bravo was not excluded: %+v", got)
			}
		}
	})

	t.Run("empty when no other hosts", func(t *testing.T) {
		got := teleportHostChoices("laptop", "", "laptop", "", nil)
		if len(got) != 0 {
			t.Fatalf("got = %+v, want empty", got)
		}
	})
}

func assertChoicesEqual(t *testing.T, got, want []hostChoice) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("choices = %+v, want %+v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("choice[%d] = %+v, want %+v (all: %+v)", i, got[i], want[i], got)
		}
	}
}

func TestRunHostPicker(t *testing.T) {
	choices := []hostChoice{
		{Host: "duvel", Connected: true, Default: true},
		{Host: "orval", Connected: true},
		{Host: "chimay", Connected: false},
	}
	prompt := hostPickerPrompt{Header: "Teleport %5 to:", Action: "teleport"}

	cases := []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{"enter picks default", "\r", "duvel", true},
		{"down arrow picks second", "\x1b[B\r", "orval", true},
		{"ss3 down then up picks first", "\x1bOB\x1bOA\r", "duvel", true},
		{"down clamps at end", "\x1b[B\x1b[B\x1b[B\r", "chimay", true},
		{"ctrl-n and ctrl-p", "\x0e\x0e\x10\r", "orval", true},
		{"tab and shift-tab", "\t\t\x1b[Z\r", "orval", true},
		{"type to filter", "orv\r", "orval", true},
		{"case-insensitive filter", "CHIM\r", "chimay", true},
		{"backspace edits filter", "orx\x7f\r", "orval", true},
		{"ctrl-u clears filter", "zz\x15\x1b[B\r", "orval", true},
		{"enter on empty filter does not select", "zzz\r\x15\r", "duvel", true},
		{"unknown CSI sequence ignored", "\x1b[C\r", "duvel", true},
		{"esc cancels", "\x1b", "", false},
		{"ctrl-c cancels", "\x03", "", false},
		{"eof cancels", "", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			got, ok, err := runHostPicker(strings.NewReader(tc.input), &out, prompt, choices, 60, 14)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}

	// Verify split reads (ESC delivered alone cancels, ESC[B delivered as one read moves).
	t.Run("split read arrow then enter", func(t *testing.T) {
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write([]byte("\x1b[B"))
			_, _ = pw.Write([]byte("\r"))
			_ = pw.Close()
		}()
		var out bytes.Buffer
		got, ok, err := runHostPicker(pr, &out, hostPickerPrompt{Header: "New window on:", Action: "open"}, choices, 60, 14)
		if err != nil || !ok || got != "orval" {
			t.Fatalf("got (%q, %v, %v), want (orval, true, nil)", got, ok, err)
		}
		if !strings.Contains(out.String(), "New window on:") || !strings.Contains(out.String(), "Enter: open") {
			t.Errorf("picker output missing custom prompt:\n%s", out.String())
		}
	})
}

func TestResolveViewerTarget(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Regular local pane has no viewer target.
	localPane := f.local.Display("main:", "#{pane_id}")
	if got := resolveViewerTarget(ctx, localPane); got != "" {
		t.Fatalf("local pane resolved to %q, want empty", got)
	}

	// Single-pane window opened by `telepane open` carries a window option.
	win := mustRun(t, "open", "--print", "remotebox:%7")
	viewerPane := f.local.Display(win, "#{pane_id}")
	if got := resolveViewerTarget(ctx, viewerPane); got != "remotebox:%7" {
		t.Fatalf("open viewer pane = %q, want remotebox:%%7", got)
	}

	// Splitting that window adds a local sibling: the sibling must NOT inherit
	// the window option as a viewer target, while a pane-level option still applies.
	sibling := f.local.Run("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", viewerPane, "sleep 600")
	if got := resolveViewerTarget(ctx, sibling); got != "" {
		t.Fatalf("split sibling resolved to %q, want empty", got)
	}
	f.local.Run("set-option", "-p", "-t", viewerPane, targetOption, "remotebox:%7")
	if got := resolveViewerTarget(ctx, viewerPane); got != "remotebox:%7" {
		t.Fatalf("pane-option viewer = %q, want remotebox:%%7", got)
	}
}

func TestTeleportFlagValidation(t *testing.T) {
	f := newFixture(t)
	_ = f

	if _, err := run(t, "teleport", "--popup", "--to-addr", "127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "--popup") {
		t.Fatalf("popup+to-addr err = %v", err)
	}
	if _, err := run(t, "teleport", "--pick", "--to-addr", "127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "--pick") {
		t.Fatalf("pick+to-addr err = %v", err)
	}
	if _, err := run(t, "teleport"); err == nil || !strings.Contains(err.Error(), "--to is required") {
		t.Fatalf("no --to without default err = %v", err)
	}

	// --popup outside tmux refuses clearly.
	t.Setenv("TMUX", "")
	if _, err := run(t, "teleport", "--popup"); err == nil || !strings.Contains(err.Error(), "requires tmux") {
		t.Fatalf("popup outside tmux err = %v", err)
	}
}

func TestTeleportPickNeedsTerminal(t *testing.T) {
	f := newFixture(t)
	f.cacheHost(t, "remotebox")
	oldLocal := localDaemonAddr
	localDaemonAddr = func(context.Context, *config.Config) (string, error) { return "127.0.0.1:1", nil }
	t.Cleanup(func() { localDaemonAddr = oldLocal })

	in, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	cmd := NewRoot()
	cmd.SetIn(in)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"teleport", "--pick"})
	err = cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "not a terminal") {
		t.Fatalf("err = %v, want not-a-terminal refusal", err)
	}
}

func TestTeleportPopupLaunchesPickerCommand(t *testing.T) {
	f := newFixture(t)
	f.local.AttachClient("main", 80, 24)
	f.local.Eventually("client attached", func() bool {
		return strings.TrimSpace(f.local.Run("list-clients", "-F", "#{client_name}")) != ""
	})

	// Replace the stub with one that records its argv and env, then exits 0.
	outFile := filepath.Join(t.TempDir(), "popup.out")
	script := "#!/bin/sh\n{\n  for a; do printf '[%s] ' \"$a\"; done\n  echo\n  echo \"RD=${TELEPANE_RUNTIME_DIR} CFG=${TELEPANE_CONFIG}\"\n} > " + outFile + "\n"
	if err := os.WriteFile(f.stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// Clear TMUX_PANE to match `tmux run-shell -b`, and include a '#' in --dir
	// to verify format escaping inside `run-shell -b -C`.
	t.Setenv("TMUX_PANE", "")
	activePane := f.local.Display("main:", "#{pane_id}")
	mustRun(t, "teleport", "--popup", "--to", "duvel", "--dir", "/tmp/work#1", "--force")

	f.local.Eventually("popup command to run", func() bool {
		_, err := os.Stat(outFile)
		return err == nil
	})
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{
		"[teleport] [--pick] [--to] [duvel] [--dir] [/tmp/work#1] [--force] [--] [" + activePane + "]",
		"RD=" + f.runtimeDir,
		"CFG=" + f.configFile,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("popup output missing %q:\n%s", want, got)
		}
	}
}

func TestBuildPopupCommand(t *testing.T) {
	got := buildPopupCommand("/bin/tp", "/etc/tp.toml", "%5", teleportFlags{
		to: "duvel", dir: "/work", session: "dev", keep: true, force: true,
		replaceSession: true, noHistory: true, noOpen: true,
	})
	want := []string{
		"/bin/tp", "--config", "/etc/tp.toml", "teleport", "--pick",
		"--to", "duvel", "--dir", "/work", "--session", "dev",
		"--keep", "--force", "--replace-session", "--no-history", "--no-open",
		"--", "%5",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestTeleportPopupNoClientFails(t *testing.T) {
	f := newFixture(t)
	_ = f
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runTeleportPopup(ctx, "", teleportFlags{})
	if err == nil || !strings.Contains(err.Error(), "no attached tmux client") {
		t.Fatalf("err = %v, want no attached tmux client", err)
	}
}
