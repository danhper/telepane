package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/notify"
	"github.com/danhper/telepane/internal/service"
	"github.com/danhper/telepane/internal/tmuxctl"
)

// ConfigFile checks that the config file at path (or the default path when
// empty) parses. A missing file is fine: the config is optional.
func ConfigFile(path string) Check {
	return func(context.Context) Result {
		const name = "config"
		if path == "" {
			path = config.Path()
		}
		_, statErr := os.Stat(path)
		exists := statErr == nil
		if _, err := config.Load(path); err != nil {
			return Result{name, Fail, err.Error(), "fix the file, or remove it to use the defaults"}
		}
		if !exists {
			return Result{Name: name, Level: OK, Message: path + " does not exist, using defaults"}
		}
		return Result{Name: name, Level: OK, Message: path + " parses"}
	}
}

// TmuxVersion checks that the target's tmux binary exists and is new enough.
func TmuxVersion(target tmuxctl.Target) Check {
	return func(ctx context.Context) Result {
		const name = "tmux binary"
		v, err := target.Version(ctx)
		if errors.Is(err, tmuxctl.ErrNoTmux) || errors.Is(err, fs.ErrNotExist) {
			return Result{name, Fail, "tmux not found", fmt.Sprintf("install tmux %d.%d or newer, or set tmux.binary in the config", tmuxctl.MinMajor, tmuxctl.MinMinor)}
		}
		if err != nil {
			return Result{name, Fail, err.Error(), "check that the tmux binary runs"}
		}
		if !v.Supported() {
			return Result{name, Fail,
				fmt.Sprintf("found tmux %s, need %d.%d or newer", v, tmuxctl.MinMajor, tmuxctl.MinMinor),
				"upgrade tmux, or point tmux.binary in the config at a newer build"}
		}
		return Result{Name: name, Level: OK, Message: v.String()}
	}
}

// TmuxServer checks that the configured tmux server is running. A stopped
// server is a warning: it starts with the first session.
func TmuxServer(target tmuxctl.Target) Check {
	return func(ctx context.Context) Result {
		const name = "tmux server"
		if target.Running(ctx) {
			return Result{Name: name, Level: OK, Message: "running"}
		}
		return Result{name, Warn, "not running", "start tmux; the daemon has nothing to show until a server is up"}
	}
}

// RuntimeDir checks that dir exists or can be created, and is writable.
func RuntimeDir(dir string) Check {
	return func(context.Context) Result {
		const name = "runtime dir"
		hint := "make " + dir + " writable, or set " + config.EnvRuntimeDir
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Result{name, Fail, err.Error(), hint}
		}
		f, err := os.CreateTemp(dir, ".doctor-*")
		if err != nil {
			return Result{name, Fail, "not writable: " + err.Error(), hint}
		}
		f.Close()
		_ = os.Remove(filepath.Join(dir, filepath.Base(f.Name())))
		return Result{Name: name, Level: OK, Message: dir + " is writable"}
	}
}

// StatusReader is the part of service.Manager the service check needs.
type StatusReader interface {
	Status() (service.Status, error)
}

// Service checks that the daemon is installed as a service and running. Not
// installed is a warning: the daemon can be run by hand.
func Service(m StatusReader) Check {
	return func(context.Context) Result {
		const name = "service"
		st, err := m.Status()
		switch {
		case err != nil:
			return Result{name, Warn, err.Error(), "run `telepane daemon` yourself"}
		case !st.Installed:
			return Result{name, Warn, "not installed", "run `telepane service install`"}
		case !st.Running:
			return Result{name, Fail, "installed but not running (" + st.Detail + ")", "run `telepane service restart`, then check the service logs"}
		}
		return Result{Name: name, Level: OK, Message: "running (" + st.Detail + ")"}
	}
}

// Notifier checks that this machine can show a desktop notification, which is
// what `telepane notify` delivers here. Without one, notifications routed to
// this machine fail, so it is a warning.
func Notifier(s *notify.SystemSender) Check {
	return func(context.Context) Result {
		const name = "notifier"
		bin, err := s.Available()
		if err != nil {
			return Result{name, Warn, err.Error(), "install notify-send (libnotify), or set notify.command in the config"}
		}
		return Result{Name: name, Level: OK, Message: bin}
	}
}
