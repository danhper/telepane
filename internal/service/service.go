// Package service installs the telepane daemon as a user service: a systemd
// user unit on Linux and a launchd agent on macOS. Every system interaction
// goes through an injectable Runner and injectable paths so tests never touch
// the real service manager.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// Label is the launchd label of the agent.
	Label = "com.github.danhper.telepane"
	// Unit is the name of the systemd user unit.
	Unit = "telepane.service"

	// launchdPath lets the daemon find tmux and tailscale: launchd agents do
	// not inherit the login shell's PATH, and Homebrew is not on the default.
	launchdPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

	commandTimeout = 30 * time.Second
)

// Runner runs an external command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner is the real Runner.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// Manager installs and controls the telepane user service.
type Manager struct {
	// GOOS selects the service manager: "linux" or "darwin".
	GOOS string
	// Home is the user's home directory.
	Home string
	// ConfigHome is $XDG_CONFIG_HOME, used on Linux. Empty means Home/.config.
	ConfigHome string
	// User is the login name, used for the lingering check on Linux.
	User string
	// UID is the numeric user id, used for launchd's gui/<uid> domain.
	UID int
	// Binary is the resolved path of the telepane executable. The unit
	// references this path, so an in-place upgrade keeps working.
	Binary string
	// ConfigPath is passed to the daemon as --config when not empty.
	ConfigPath string
	// EnvPath is the PATH the daemon runs with. Service managers start units
	// with a minimal PATH that misses tmux and tailscale when they come from
	// Homebrew, mise, nix and the like, so Install records the PATH of the
	// shell it was run from.
	EnvPath string
	// Run executes external commands.
	Run Runner
	// Stdout receives hints and progress lines.
	Stdout io.Writer
}

// Status describes the installed service.
type Status struct {
	Installed bool
	Running   bool
	// Path is the unit or plist file.
	Path string
	// Detail is a short human-readable summary, such as "active, enabled".
	Detail string
}

// New returns a Manager for the real environment.
func New() (*Manager, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the telepane binary: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	user := os.Getenv("USER")
	if user == "" {
		user = os.Getenv("LOGNAME")
	}
	return &Manager{
		GOOS:       runtime.GOOS,
		Home:       home,
		ConfigHome: os.Getenv("XDG_CONFIG_HOME"),
		User:       user,
		UID:        os.Getuid(),
		Binary:     exe,
		EnvPath:    os.Getenv("PATH"),
		Run:        ExecRunner,
		Stdout:     os.Stdout,
	}, nil
}

func (m *Manager) out() io.Writer {
	if m.Stdout == nil {
		return io.Discard
	}
	return m.Stdout
}

func (m *Manager) supported() error {
	if m.GOOS != "linux" && m.GOOS != "darwin" {
		return fmt.Errorf("running telepane as a service is not supported on %s; run `telepane daemon` yourself", m.GOOS)
	}
	return nil
}

// Path returns where the unit or plist file lives.
func (m *Manager) Path() (string, error) {
	if err := m.supported(); err != nil {
		return "", err
	}
	if m.GOOS == "darwin" {
		return filepath.Join(m.Home, "Library", "LaunchAgents", Label+".plist"), nil
	}
	base := m.ConfigHome
	if base == "" {
		base = filepath.Join(m.Home, ".config")
	}
	return filepath.Join(base, "systemd", "user", Unit), nil
}

func (m *Manager) logDir() string {
	return filepath.Join(m.Home, "Library", "Logs", "telepane")
}

func (m *Manager) domain() string { return "gui/" + strconv.Itoa(m.UID) }

func (m *Manager) target() string { return m.domain() + "/" + Label }

func (m *Manager) run(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	return m.Run(ctx, name, args...)
}

// must runs a command and wraps a failure with its output.
func (m *Manager) must(name string, args ...string) error {
	out, err := m.run(name, args...)
	if err != nil {
		return fmt.Errorf("%s %s failed: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Render returns the unit or plist content for the manager's settings.
func (m *Manager) Render() (string, error) {
	if err := m.supported(); err != nil {
		return "", err
	}
	if m.GOOS == "darwin" {
		return renderPlist(m.Binary, m.ConfigPath, m.logDir(), joinPath(m.EnvPath, launchdPath)), nil
	}
	return renderUnit(m.Binary, m.ConfigPath, m.EnvPath), nil
}

// Install writes the service definition, enables it and starts it. Installing
// again replaces the definition and restarts the daemon.
func (m *Manager) Install() error {
	path, err := m.Path()
	if err != nil {
		return err
	}
	if m.Binary == "" {
		return errors.New("path of the telepane binary is unknown")
	}
	content, _ := m.Render()
	_, statErr := os.Stat(path)
	existed := statErr == nil

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if m.GOOS == "darwin" {
		if err := os.MkdirAll(m.logDir(), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return err
	}

	if m.GOOS == "darwin" {
		// bootout is asynchronous on macOS; if bootstrap races with teardown
		// and fails, retry briefly before giving up.
		_, _ = m.run("launchctl", "bootout", m.target())
		if err := m.bootstrapWithRetry(path); err != nil {
			return err
		}
	} else {
		if err := m.must("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if err := m.must("systemctl", "--user", "enable", "--now", Unit); err != nil {
			return err
		}
		if existed {
			// enable --now leaves a running daemon on the old definition.
			if err := m.must("systemctl", "--user", "restart", Unit); err != nil {
				return err
			}
		}
	}
	fmt.Fprintf(m.out(), "installed %s\n", path)
	if m.GOOS == "linux" {
		m.lingerHint()
	}
	return nil
}

func (m *Manager) lingerHint() {
	if m.User == "" {
		return
	}
	out, err := m.run("loginctl", "show-user", m.User, "-p", "Linger")
	if err != nil || strings.TrimSpace(string(out)) != "Linger=no" {
		return
	}
	fmt.Fprintln(m.out(), "note: lingering is off, so the daemon stops when you log out; run `loginctl enable-linger` to keep it running")
}

// Uninstall stops, disables and removes the service. It succeeds when the
// service is not installed.
func (m *Manager) Uninstall() error {
	path, err := m.Path()
	if err != nil {
		return err
	}
	if m.GOOS == "darwin" {
		_, _ = m.run("launchctl", "bootout", m.target())
	} else {
		_, _ = m.run("systemctl", "--user", "disable", "--now", Unit)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if m.GOOS == "linux" {
		_, _ = m.run("systemctl", "--user", "daemon-reload")
	}
	return nil
}

// bootoutRetryDelay is the wait between retries when launchctl bootstrap races
// with an asynchronous launchctl bootout. Variable so tests can shorten it.
var bootoutRetryDelay = 200 * time.Millisecond

func (m *Manager) bootstrapWithRetry(path string) error {
	var err error
	for attempt := range 6 {
		if attempt > 0 {
			time.Sleep(bootoutRetryDelay)
		}
		err = m.must("launchctl", "bootstrap", m.domain(), path)
		if err == nil {
			return nil
		}
	}
	return err
}

// Start starts the installed service.
func (m *Manager) Start() error {
	path, err := m.Path()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("service is not installed (%s); run `telepane service install` first", path)
		}
		return err
	}
	if m.GOOS == "linux" {
		return m.must("systemctl", "--user", "start", Unit)
	}
	if _, printErr := m.run("launchctl", "print", m.target()); printErr != nil {
		return m.must("launchctl", "bootstrap", m.domain(), path)
	}
	return m.must("launchctl", "kickstart", m.target())
}

// Stop stops the installed service without removing it.
func (m *Manager) Stop() error {
	path, err := m.Path()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("service is not installed (%s); run `telepane service install` first", path)
		}
		return err
	}
	if m.GOOS == "linux" {
		return m.must("systemctl", "--user", "stop", Unit)
	}
	_, _ = m.run("launchctl", "bootout", m.target())
	return nil
}

// LogPath returns the daemon log file path on macOS, or "" on Linux (where logs
// live in the systemd user journal).
func (m *Manager) LogPath() string {
	if m.GOOS == "darwin" {
		return filepath.Join(m.logDir(), "daemon.log")
	}
	return ""
}

// Restart restarts the installed service.
func (m *Manager) Restart() error {
	path, err := m.Path()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("service is not installed (%s); run `telepane service install` first", path)
		}
		return err
	}
	if m.GOOS == "linux" {
		if err := m.must("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		return m.must("systemctl", "--user", "restart", Unit)
	}
	out, err := m.run("launchctl", "kickstart", "-k", m.target())
	if err == nil {
		return nil
	}
	// A plist on disk that is not loaded yet: load it instead.
	if _, printErr := m.run("launchctl", "print", m.target()); printErr != nil {
		return m.must("launchctl", "bootstrap", m.domain(), path)
	}
	return fmt.Errorf("launchctl kickstart failed: %w (%s)", err, strings.TrimSpace(string(out)))
}

// Status reports whether the service is installed and running. It only reads.
func (m *Manager) Status() (Status, error) {
	path, err := m.Path()
	if err != nil {
		return Status{}, err
	}
	st := Status{Path: path}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			st.Detail = "not installed"
			return st, nil
		}
		return st, err
	}
	st.Installed = true
	if m.GOOS == "darwin" {
		out, err := m.run("launchctl", "print", m.target())
		if err != nil {
			st.Detail = "not loaded"
			return st, nil
		}
		st.Detail = "loaded"
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if state, ok := strings.CutPrefix(line, "state = "); ok {
				st.Detail = state
				st.Running = state == "running"
				break
			}
		}
		return st, nil
	}
	active, _ := m.run("systemctl", "--user", "is-active", Unit)
	enabled, _ := m.run("systemctl", "--user", "is-enabled", Unit)
	a := firstLine(active)
	e := firstLine(enabled)
	st.Running = a == "active"
	st.Detail = a + ", " + e
	return st, nil
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if s == "" {
		return "unknown"
	}
	return s
}

// joinPath concatenates PATH lists, dropping empty and repeated entries.
func joinPath(lists ...string) string {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for _, dir := range strings.Split(list, ":") {
			if dir == "" || seen[dir] {
				continue
			}
			seen[dir] = true
			out = append(out, dir)
		}
	}
	return strings.Join(out, ":")
}

func renderUnit(binary, configPath, envPath string) string {
	exec := systemdQuote(binary) + " daemon"
	if configPath != "" {
		exec += " --config " + systemdQuote(configPath)
	}
	env := ""
	if envPath = joinPath(envPath); envPath != "" {
		env = "Environment=" + systemdQuote("PATH="+envPath) + "\n"
	}
	// A user unit cannot order itself after the system's network-online.target
	// or tailscaled.service, so the daemon must tolerate Tailscale coming up
	// late; Restart= covers the case where it gives up. KillMode=mixed sends
	// the stop signal to the daemon alone, so that it can put pinned tmux
	// windows back before its children are killed.
	return fmt.Sprintf(`[Unit]
Description=telepane daemon
After=network.target

[Service]
ExecStart=%s
%sRestart=on-failure
RestartSec=5
KillMode=mixed

[Install]
WantedBy=default.target
`, exec, env)
}

func systemdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`)
	return `"` + r.Replace(s) + `"`
}

func renderPlist(binary, configPath, logDir, envPath string) string {
	var args bytes.Buffer
	fmt.Fprintf(&args, "    <string>%s</string>\n    <string>daemon</string>\n", xmlEscape(binary))
	if configPath != "" {
		fmt.Fprintf(&args, "    <string>--config</string>\n    <string>%s</string>\n", xmlEscape(configPath))
	}
	logPath := xmlEscape(filepath.Join(logDir, "daemon.log"))
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
%s  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>%s</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, Label, args.String(), xmlEscape(envPath), logPath, logPath)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}
