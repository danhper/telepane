package doctor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/service"
	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

var ctx = context.Background()

func fakeTmux(t *testing.T, version string) tmuxctl.Target {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tmux")
	script := "#!/bin/sh\necho '" + version + "'\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return tmuxctl.Target{Binary: p, SocketName: "doctor-unused"}
}

func TestRunAndPrint(t *testing.T) {
	checks := []Check{
		func(context.Context) Result { return Result{Name: "a", Level: OK, Message: "fine", Hint: "ignored"} },
		func(context.Context) Result { return Result{"b", Warn, "meh", "do x"} },
	}
	res := Run(ctx, checks)
	var buf bytes.Buffer
	if Print(&buf, res) {
		t.Error("warn must not fail")
	}
	want := "[ok  ] a: fine\n[warn] b: meh\n       hint: do x\n"
	if buf.String() != want {
		t.Errorf("got %q", buf.String())
	}
	res = append(res, Result{"c", Fail, "bad", "fix"})
	buf.Reset()
	if !Print(&buf, res) || !strings.Contains(buf.String(), "[fail] c: bad\n       hint: fix\n") {
		t.Errorf("got %q", buf.String())
	}
}

func TestConfigFile(t *testing.T) {
	dir := t.TempDir()
	r := ConfigFile(filepath.Join(dir, "missing.toml"))(ctx)
	if r.Level != OK || !strings.Contains(r.Message, "does not exist") {
		t.Errorf("missing: %+v", r)
	}
	good := filepath.Join(dir, "good.toml")
	must(t, os.WriteFile(good, []byte("[listen]\nport = 7000\n"), 0o644))
	if r := ConfigFile(good)(ctx); r.Level != OK || !strings.Contains(r.Message, good) {
		t.Errorf("good: %+v", r)
	}
	bad := filepath.Join(dir, "bad.toml")
	must(t, os.WriteFile(bad, []byte("nonsense = 1\n"), 0o644))
	if r := ConfigFile(bad)(ctx); r.Level != Fail || r.Hint == "" {
		t.Errorf("bad: %+v", r)
	}
}

func TestTmuxVersion(t *testing.T) {
	if r := TmuxVersion(fakeTmux(t, "tmux 3.8"))(ctx); r.Level != OK {
		t.Errorf("supported: %+v", r)
	}
	r := TmuxVersion(fakeTmux(t, "tmux 3.4"))(ctx)
	if r.Level != Fail || !strings.Contains(r.Message, "tmux 3.4") || !strings.Contains(r.Message, "3.8") {
		t.Errorf("old: %+v", r)
	}
	r = TmuxVersion(tmuxctl.Target{Binary: filepath.Join(t.TempDir(), "nope")})(ctx)
	if r.Level != Fail || r.Message != "tmux not found" {
		t.Errorf("missing: %+v", r)
	}
}

func TestTmuxServer(t *testing.T) {
	srv := tmuxtest.Start(t)
	if r := TmuxServer(srv.Target)(ctx); r.Level != OK {
		t.Errorf("running: %+v", r)
	}
	down := tmuxctl.Target{SocketPath: filepath.Join(t.TempDir(), "none.sock")}
	if r := TmuxServer(down)(ctx); r.Level != Warn || r.Hint == "" {
		t.Errorf("down: %+v", r)
	}
}

func TestRuntimeDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	if r := RuntimeDir(dir)(ctx); r.Level != OK {
		t.Errorf("create: %+v", r)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("probe file left behind: %v", entries)
	}
	file := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(file, nil, 0o644))
	if r := RuntimeDir(filepath.Join(file, "sub"))(ctx); r.Level != Fail {
		t.Errorf("blocked: %+v", r)
	}
	if os.Getuid() != 0 {
		ro := filepath.Join(t.TempDir(), "ro")
		must(t, os.Mkdir(ro, 0o500))
		if r := RuntimeDir(ro)(ctx); r.Level != Fail || !strings.Contains(r.Message, "not writable") {
			t.Errorf("read-only: %+v", r)
		}
	}
}

type fakeStatus struct {
	st  service.Status
	err error
}

func (f fakeStatus) Status() (service.Status, error) { return f.st, f.err }

func TestService(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    fakeStatus
		want Level
	}{
		{"running", fakeStatus{st: service.Status{Installed: true, Running: true, Detail: "active, enabled"}}, OK},
		{"stopped", fakeStatus{st: service.Status{Installed: true, Detail: "inactive, enabled"}}, Fail},
		{"absent", fakeStatus{}, Warn},
		{"unsupported", fakeStatus{err: errors.New("not supported")}, Warn},
	} {
		if r := Service(tc.f)(ctx); r.Level != tc.want {
			t.Errorf("%s: %+v", tc.name, r)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
