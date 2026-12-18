package service

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

type call struct {
	Name string
	Args []string
}

type fake struct {
	calls []call
	// reply maps "name arg arg" prefixes to canned output; err maps to errors.
	reply map[string]string
	fail  map[string]bool
}

func (f *fake) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{name, args})
	key := name + " " + strings.Join(args, " ")
	for p, out := range f.reply {
		if strings.HasPrefix(key, p) {
			if f.fail[p] {
				return []byte(out), errors.New("exit status 1")
			}
			return []byte(out), nil
		}
	}
	for p := range f.fail {
		if strings.HasPrefix(key, p) {
			return nil, errors.New("exit status 1")
		}
	}
	return nil, nil
}

func newMgr(t *testing.T, goos string) (*Manager, *fake, *bytes.Buffer) {
	t.Helper()
	f := &fake{reply: map[string]string{}, fail: map[string]bool{}}
	out := &bytes.Buffer{}
	return &Manager{
		GOOS:   goos,
		Home:   t.TempDir(),
		User:   "alice",
		UID:    501,
		Binary: "/opt/bin/telepane",
		Run:    f.run,
		Stdout: out,
	}, f, out
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs:\n%s", name, got)
	}
}

func TestGoldenContent(t *testing.T) {
	for _, tc := range []struct{ goos, cfg, file string }{
		{"linux", "", "telepane.service"},
		{"linux", "/home/a b/cfg.toml", "telepane-config.service"},
		{"darwin", "", "telepane.plist"},
		{"darwin", "/Users/a/cfg&.toml", "telepane-config.plist"},
	} {
		m, _, _ := newMgr(t, tc.goos)
		m.Home = "/Users/alice"
		m.ConfigPath = tc.cfg
		got, err := m.Render()
		if err != nil {
			t.Fatal(err)
		}
		golden(t, tc.file, got)
	}
}

func TestPaths(t *testing.T) {
	m, _, _ := newMgr(t, "linux")
	m.ConfigHome = "/xdg"
	if p, _ := m.Path(); p != "/xdg/systemd/user/telepane.service" {
		t.Errorf("xdg path %q", p)
	}
	m.ConfigHome = ""
	if p, _ := m.Path(); p != filepath.Join(m.Home, ".config/systemd/user/telepane.service") {
		t.Errorf("default path %q", p)
	}
	d, _, _ := newMgr(t, "darwin")
	if p, _ := d.Path(); p != filepath.Join(d.Home, "Library/LaunchAgents/com.github.danhper.telepane.plist") {
		t.Errorf("darwin path %q", p)
	}
}

func TestUnsupportedOS(t *testing.T) {
	m, f, _ := newMgr(t, "windows")
	for name, fn := range map[string]func() error{
		"install":   m.Install,
		"uninstall": m.Uninstall,
		"restart":   m.Restart,
		"status":    func() error { _, err := m.Status(); return err },
	} {
		if err := fn(); err == nil || !strings.Contains(err.Error(), "not supported") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("unexpected calls %v", f.calls)
	}
}

func sc(args ...string) call { return call{"systemctl", append([]string{"--user"}, args...)} }
func lc(args ...string) call { return call{"launchctl", args} }

func TestInstallLinux(t *testing.T) {
	m, f, out := newMgr(t, "linux")
	f.reply["loginctl"] = "Linger=yes\n"
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	want := []call{
		sc("daemon-reload"),
		sc("enable", "--now", Unit),
		{"loginctl", []string{"show-user", "alice", "-p", "Linger"}},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v", f.calls)
	}
	p, _ := m.Path()
	data, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(data), `ExecStart="/opt/bin/telepane" daemon`) {
		t.Errorf("unit: %v %s", err, data)
	}
	if strings.Contains(out.String(), "linger") {
		t.Errorf("unexpected hint: %s", out)
	}
}

func TestInstallLinuxIdempotentRestarts(t *testing.T) {
	m, f, _ := newMgr(t, "linux")
	m.ConfigPath = "/c.toml"
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	m.Binary = "/new/telepane"
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	want := []call{
		sc("daemon-reload"),
		sc("enable", "--now", Unit),
		sc("restart", Unit),
		{"loginctl", []string{"show-user", "alice", "-p", "Linger"}},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v", f.calls)
	}
	p, _ := m.Path()
	data, _ := os.ReadFile(p)
	if !strings.Contains(string(data), `"/new/telepane" daemon --config "/c.toml"`) {
		t.Errorf("unit not replaced: %s", data)
	}
}

func TestLingerHint(t *testing.T) {
	m, f, out := newMgr(t, "linux")
	f.reply["loginctl"] = "Linger=no\n"
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "loginctl enable-linger") {
		t.Errorf("no hint: %s", out)
	}
	for _, c := range f.calls {
		if c.Name == "loginctl" && c.Args[0] != "show-user" {
			t.Errorf("must not change lingering: %v", c)
		}
	}
}

func TestInstallLinuxEnableFails(t *testing.T) {
	m, f, _ := newMgr(t, "linux")
	f.reply["systemctl --user enable"] = "boom"
	f.fail["systemctl --user enable"] = true
	err := m.Install()
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v", err)
	}
}

func TestInstallDarwin(t *testing.T) {
	m, f, out := newMgr(t, "darwin")
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	p, _ := m.Path()
	want := []call{
		lc("bootout", "gui/501/"+Label),
		lc("bootstrap", "gui/501", p),
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v", f.calls)
	}
	if _, err := os.Stat(filepath.Join(m.Home, "Library/Logs/telepane")); err != nil {
		t.Errorf("log dir: %v", err)
	}
	if strings.Contains(out.String(), "linger") {
		t.Errorf("darwin must not print linger hint")
	}
}

func TestUninstall(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			m, f, _ := newMgr(t, goos)
			// Not installed: fine.
			if err := m.Uninstall(); err != nil {
				t.Fatalf("absent: %v", err)
			}
			if err := m.Install(); err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			if err := m.Uninstall(); err != nil {
				t.Fatal(err)
			}
			p, _ := m.Path()
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("file remains: %v", err)
			}
			var want []call
			if goos == "linux" {
				want = []call{sc("disable", "--now", Unit), sc("daemon-reload")}
			} else {
				want = []call{lc("bootout", "gui/501/"+Label)}
			}
			if !reflect.DeepEqual(f.calls, want) {
				t.Errorf("calls = %v", f.calls)
			}
		})
	}
}

func TestRestart(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			m, f, _ := newMgr(t, goos)
			if err := m.Restart(); err == nil || !strings.Contains(err.Error(), "not installed") {
				t.Fatalf("err = %v", err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("calls when absent: %v", f.calls)
			}
			if err := m.Install(); err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			if err := m.Restart(); err != nil {
				t.Fatal(err)
			}
			want := []call{sc("daemon-reload"), sc("restart", Unit)}
			if goos == "darwin" {
				want = []call{lc("kickstart", "-k", "gui/501/"+Label)}
			}
			if !reflect.DeepEqual(f.calls, want) {
				t.Errorf("calls = %v", f.calls)
			}
		})
	}
}

func TestRestartDarwinNotLoaded(t *testing.T) {
	m, f, _ := newMgr(t, "darwin")
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	f.fail["launchctl kickstart"] = true
	f.fail["launchctl print"] = true
	if err := m.Restart(); err != nil {
		t.Fatal(err)
	}
	p, _ := m.Path()
	want := []call{
		lc("kickstart", "-k", "gui/501/"+Label),
		lc("print", "gui/501/"+Label),
		lc("bootstrap", "gui/501", p),
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestStatusLinux(t *testing.T) {
	m, f, _ := newMgr(t, "linux")
	st, err := m.Status()
	if err != nil || st.Installed || len(f.calls) != 0 {
		t.Fatalf("absent: %+v %v %v", st, err, f.calls)
	}
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	f.reply["systemctl --user is-active"] = "active\n"
	f.reply["systemctl --user is-enabled"] = "enabled\n"
	st, err = m.Status()
	if err != nil || !st.Installed || !st.Running || st.Detail != "active, enabled" {
		t.Fatalf("%+v %v", st, err)
	}
	want := []call{sc("is-active", Unit), sc("is-enabled", Unit)}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v", f.calls)
	}
	f.reply["systemctl --user is-active"] = "inactive\n"
	f.fail["systemctl --user is-active"] = true
	st, _ = m.Status()
	if st.Running || st.Detail != "inactive, enabled" {
		t.Errorf("%+v", st)
	}
}

func TestStatusDarwin(t *testing.T) {
	m, f, _ := newMgr(t, "darwin")
	if err := m.Install(); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	f.reply["launchctl print"] = "gui/501/x = {\n\tstate = running\n\tpid = 42\n}\n"
	st, err := m.Status()
	if err != nil || !st.Running || st.Detail != "running" {
		t.Fatalf("%+v %v", st, err)
	}
	if !reflect.DeepEqual(f.calls, []call{lc("print", "gui/501/"+Label)}) {
		t.Errorf("calls = %v", f.calls)
	}
	f.fail["launchctl print"] = true
	st, _ = m.Status()
	if !st.Installed || st.Running || st.Detail != "not loaded" {
		t.Errorf("%+v", st)
	}
}

func TestRecordedPathReachesTheDaemon(t *testing.T) {
	linux := &Manager{GOOS: "linux", Home: "/home/u", Binary: "/opt/bin/telepane",
		EnvPath: "/home/u/.local/share/mise/shims::/usr/bin:/home/u/.local/share/mise/shims:/with%percent"}
	unit, err := linux.Render()
	if err != nil {
		t.Fatal(err)
	}
	want := "ExecStart=\"/opt/bin/telepane\" daemon\nEnvironment=\"PATH=/home/u/.local/share/mise/shims:/usr/bin:/with%%percent\"\nRestart=on-failure\n"
	if !strings.Contains(unit, want) {
		t.Fatalf("unit lacks the recorded PATH:\n%s", unit)
	}

	mac := &Manager{GOOS: "darwin", Home: "/Users/u", Binary: "/opt/bin/telepane", EnvPath: "/nix/bin:/usr/bin"}
	plist, err := mac.Render()
	if err != nil {
		t.Fatal(err)
	}
	// The recorded PATH comes first, then the defaults it does not already have.
	if !strings.Contains(plist, "<string>/nix/bin:/usr/bin:/opt/homebrew/bin:/usr/local/bin:/bin:/usr/sbin:/sbin</string>") {
		t.Fatalf("plist lacks the merged PATH:\n%s", plist)
	}
}

// install-binary makes the daemon exit with an error after replacing its
// binary and relies on the service manager starting it again.
func TestDefinitionsRestartAfterAnErrorExit(t *testing.T) {
	unit := renderUnit("/opt/bin/telepane", "", "")
	if !strings.Contains(unit, "\nRestart=on-failure\n") || strings.Contains(unit, "RestartPreventExitStatus") || strings.Contains(unit, "SuccessExitStatus") {
		t.Errorf("unit does not restart on a non-zero exit:\n%s", unit)
	}
	plist := renderPlist("/opt/bin/telepane", "", "/logs", "/usr/bin")
	if !strings.Contains(plist, "<key>KeepAlive</key>\n  <true/>") {
		t.Errorf("plist does not keep the agent alive:\n%s", plist)
	}
}

func TestStartAndStop(t *testing.T) {
	t.Run("linux", func(t *testing.T) {
		m, f, _ := newMgr(t, "linux")
		if err := m.Install(); err != nil {
			t.Fatal(err)
		}
		f.calls = nil
		if err := m.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		want := []call{sc("stop", Unit), sc("start", Unit)}
		if !reflect.DeepEqual(f.calls, want) {
			t.Fatalf("calls = %v, want %v", f.calls, want)
		}
	})
	t.Run("darwin", func(t *testing.T) {
		m, f, _ := newMgr(t, "darwin")
		if err := m.Install(); err != nil {
			t.Fatal(err)
		}
		path, _ := m.Path()
		f.calls = nil
		if err := m.Stop(); err != nil {
			t.Fatal(err)
		}
		f.fail["launchctl print"] = true
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		want := []call{
			lc("bootout", "gui/501/"+Label),
			lc("print", "gui/501/"+Label),
			lc("bootstrap", "gui/501", path),
		}
		if !reflect.DeepEqual(f.calls, want) {
			t.Fatalf("calls = %v, want %v", f.calls, want)
		}
	})
}

func TestDarwinBootstrapRetry(t *testing.T) {
	old := bootoutRetryDelay
	bootoutRetryDelay = 0
	t.Cleanup(func() { bootoutRetryDelay = old })

	m, _, _ := newMgr(t, "darwin")
	attempts := 0
	m.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "launchctl" && len(args) > 0 && args[0] == "bootstrap" {
			attempts++
			if attempts < 3 {
				return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
			}
		}
		return nil, nil
	}
	if err := m.Install(); err != nil {
		t.Fatalf("Install failed after retries: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("bootstrap attempts = %d, want 3", attempts)
	}
}
