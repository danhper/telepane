// Package config loads the telepane config file and resolves the paths the
// program uses.
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/wire"
)

// Environment overrides.
const (
	EnvConfig     = "TELEPANE_CONFIG"
	EnvRuntimeDir = "TELEPANE_RUNTIME_DIR"
)

// Config is the content of config.toml. Every field has a working default, so
// the file is optional.
type Config struct {
	Listen    Listen    `toml:"listen"`
	Tmux      Tmux      `toml:"tmux"`
	Peers     Peers     `toml:"peers"`
	Inventory Inventory `toml:"inventory"`
	Mirror    []Mirror  `toml:"mirror"`
	Viewer    Viewer    `toml:"viewer"`
	Notify    Notify    `toml:"notify"`
	Teleport  Teleport  `toml:"teleport"`
}

// Listen configures the daemon's listener.
type Listen struct {
	// Addr is the address to listen on. Empty means this host's tailnet
	// address.
	Addr string `toml:"addr"`
	Port int    `toml:"port"`
}

// Tmux selects the tmux server the daemon serves.
type Tmux struct {
	Binary     string `toml:"binary"`
	SocketName string `toml:"socket_name"`
	SocketPath string `toml:"socket_path"`
}

// Peers configures which other hosts the daemon talks to.
type Peers struct {
	// Discover finds peers among this user's Tailscale nodes.
	Discover bool `toml:"discover"`
	// Hosts lists extra peers as "name" or "name:port".
	Hosts []string `toml:"hosts"`
	// AllowUsers lists Tailscale login names accepted besides the daemon's
	// own user.
	AllowUsers []string `toml:"allow_users"`
	// AllowTags lists Tailscale ACL tags (such as "tag:dev") accepted for
	// peer discovery and incoming connections.
	AllowTags []string `toml:"allow_tags"`
}

// Inventory configures what the daemon publishes about its panes.
type Inventory struct {
	// Options lists tmux user options, such as "@pane_role", whose per-pane
	// values are included in the inventory.
	Options []string `toml:"options"`
}

// Mirror is a directory whose small files are copied to peers.
type Mirror struct {
	// Name identifies the mirror on the wire and in the cache path.
	Name string `toml:"name"`
	// Path is the directory to mirror. "~" and environment variables are
	// expanded.
	Path string `toml:"path"`
	// Include lists glob patterns, relative to Path, of files to mirror.
	// Empty means every regular file.
	Include []string `toml:"include"`
}

// Viewer configures `telepane attach` on this machine.
type Viewer struct {
	// Scrollback is the most lines of a remote pane's history that attach
	// keeps in the local terminal's scrollback. Zero turns it off: the viewer
	// then stays on the terminal's alternate screen and leaves its scrollback
	// alone.
	Scrollback int `toml:"scrollback"`
	// Clipboard says where text that a program in a remote pane copies (OSC
	// 52) goes: "auto" (the default; the local tmux buffer when attach runs
	// in tmux, and the system clipboard when there is a tool for it, else an
	// OSC 52 to the terminal), "tmux" (the local tmux buffer only), "osc52"
	// (the terminal only) or "off".
	Clipboard string `toml:"clipboard"`
	// ImagePasteKeys are the keys that paste an image from this machine's
	// clipboard into the remote pane, such as "ctrl+v". An empty list turns
	// image paste off. Nil means the default, ctrl+v.
	ImagePasteKeys []string `toml:"image_paste_keys"`
	// Predict controls speculative local echo of typed keys: "adaptive" (the
	// default; displays predictions when latency rises or a packet stalls once
	// the remote program has confirmed echoing), "always" (displays predictions
	// immediately), or "never".
	Predict string `toml:"predict"`
}

// Clipboard modes.
const (
	ClipboardAuto  = "auto"
	ClipboardTmux  = "tmux"
	ClipboardOSC52 = "osc52"
	ClipboardOff   = "off"
)

// Prediction modes, in Viewer.Predict.
const (
	PredictAdaptive = "adaptive"
	PredictAlways   = "always"
	PredictNever    = "never"
)

// DefaultImagePasteKeys is Viewer.ImagePasteKeys when the config does not set
// it: the key agent TUIs paste an image with.
var DefaultImagePasteKeys = []string{"ctrl+v"}

// Notification routes, in Notify.Route.
const (
	// RouteActive shows a notification on the machine the user used last.
	RouteActive = "active"
	// RouteLocal shows it on the machine that received it.
	RouteLocal = "local"
	// RouteAll shows it on every online machine.
	RouteAll = "all"
)

// DefaultAwayAfter is Notify.AwayAfter when the config does not set it.
const DefaultAwayAfter = "10m"

// Notify configures `telepane notify` and how the daemon shows notifications.
type Notify struct {
	// Command, when set, shows a notification instead of the built-in
	// notifier. It is run without a shell. "{title}" and "{body}" inside an
	// argument are replaced by the text; the environment also has
	// TELEPANE_TITLE, TELEPANE_BODY, TELEPANE_HOST and TELEPANE_PANE.
	Command []string `toml:"command"`
	// Route is "active" (default), "local" or "all".
	Route string `toml:"route"`
	// AwayAfter is a duration such as "10m". When no machine has been used
	// for that long, the user is away and notifications stay where they were
	// raised.
	AwayAfter string `toml:"away_after"`
}

// Away returns AwayAfter as a duration.
func (n Notify) Away() time.Duration {
	d, err := time.ParseDuration(n.AwayAfter)
	if err != nil {
		d, _ = time.ParseDuration(DefaultAwayAfter)
	}
	return d
}

// Teleport configures `telepane teleport` on this machine.
type Teleport struct {
	// DefaultHost is the host used when `telepane teleport` is run without
	// --to, and the host pre-selected in `--pick` and `--popup`.
	DefaultHost string `toml:"default_host"`
}

// DefaultScrollback is Viewer.Scrollback when the config does not set it.
const DefaultScrollback = 10_000

// MaxScrollback is the largest Viewer.Scrollback.
const MaxScrollback = 100_000

// Default returns the configuration used when no file exists.
func Default() *Config {
	return &Config{
		Listen: Listen{Port: wire.DefaultPort},
		Peers:  Peers{Discover: true},
		Viewer: Viewer{
			Scrollback:     DefaultScrollback,
			Clipboard:      ClipboardAuto,
			ImagePasteKeys: DefaultImagePasteKeys,
			Predict:        PredictAdaptive,
		},
		Notify: Notify{Route: RouteActive, AwayAfter: DefaultAwayAfter},
	}
}

// Load reads the config file at path, or at Path() when path is empty. A
// missing file yields the defaults.
func Load(path string) (*Config, error) {
	if path == "" {
		path = Path()
	}
	cfg := Default()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	dec := toml.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			return nil, fmt.Errorf("%s: unknown setting:\n%s", path, strict.String())
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.Listen.Addr != "" {
		if strings.ContainsAny(c.Listen.Addr, " \t\r\n") {
			return fmt.Errorf("listen.addr %q must not contain whitespace", c.Listen.Addr)
		}
		if _, _, err := net.SplitHostPort(c.Listen.Addr); err == nil {
			return fmt.Errorf("listen.addr %q must be a host or IP without a port (use listen.port for the port)", c.Listen.Addr)
		}
	}
	if c.Listen.Port <= 0 || c.Listen.Port > 65535 {
		return fmt.Errorf("listen.port %d is not a valid port", c.Listen.Port)
	}
	if c.Tmux.SocketName != "" && c.Tmux.SocketPath != "" {
		return errors.New("tmux.socket_name and tmux.socket_path cannot both be set")
	}
	for _, opt := range c.Inventory.Options {
		if opt == "" || strings.ContainsAny(opt, " \t\r\n#{}|\x1f") {
			return fmt.Errorf("inventory.options: invalid tmux option %q", opt)
		}
	}
	if c.Viewer.Scrollback < 0 || c.Viewer.Scrollback > MaxScrollback {
		return fmt.Errorf("viewer.scrollback %d is not between 0 and %d", c.Viewer.Scrollback, MaxScrollback)
	}
	switch c.Viewer.Clipboard {
	case "":
		c.Viewer.Clipboard = ClipboardAuto
	case ClipboardAuto, ClipboardTmux, ClipboardOSC52, ClipboardOff:
	default:
		return fmt.Errorf("viewer.clipboard %q is not one of auto, tmux, osc52, off", c.Viewer.Clipboard)
	}
	if c.Viewer.ImagePasteKeys == nil {
		c.Viewer.ImagePasteKeys = DefaultImagePasteKeys
	}
	for _, k := range c.Viewer.ImagePasteKeys {
		if _, err := KeyEncodings(k); err != nil {
			return fmt.Errorf("viewer.image_paste_keys: %w", err)
		}
	}
	switch c.Viewer.Predict {
	case "":
		c.Viewer.Predict = PredictAdaptive
	case PredictAdaptive, PredictAlways, PredictNever:
	default:
		return fmt.Errorf("viewer.predict %q is not one of adaptive, always, never", c.Viewer.Predict)
	}
	switch c.Notify.Route {
	case RouteActive, RouteLocal, RouteAll:
	default:
		return fmt.Errorf("notify.route %q is not %q, %q or %q", c.Notify.Route, RouteActive, RouteLocal, RouteAll)
	}
	if d, err := time.ParseDuration(c.Notify.AwayAfter); err != nil || d <= 0 {
		return fmt.Errorf("notify.away_after %q is not a positive duration such as \"10m\"", c.Notify.AwayAfter)
	}
	if len(c.Notify.Command) > 0 && c.Notify.Command[0] == "" {
		return errors.New("notify.command starts with an empty program name")
	}
	if h := c.Teleport.DefaultHost; h != "" {
		if strings.ContainsFunc(h, func(r rune) bool { return r <= 0x20 || r == 0x7f || r == ':' }) {
			return fmt.Errorf("teleport.default_host %q must be a host name without spaces or a port", h)
		}
	}
	for _, tag := range c.Peers.AllowTags {
		if !strings.HasPrefix(tag, "tag:") || len(tag) <= len("tag:") {
			return fmt.Errorf("peers.allow_tags: %q must look like \"tag:name\"", tag)
		}
	}
	seen := map[string]bool{}
	for i := range c.Mirror {
		m := &c.Mirror[i]
		if m.Name == "" || strings.ContainsAny(m.Name, `/\`) || m.Name == "." || m.Name == ".." {
			return fmt.Errorf("mirror %d: name %q must be a plain directory name", i, m.Name)
		}
		if seen[m.Name] {
			return fmt.Errorf("mirror %q is defined twice", m.Name)
		}
		seen[m.Name] = true
		if m.Path == "" {
			return fmt.Errorf("mirror %q: path is empty", m.Name)
		}
		for _, pat := range m.Include {
			if _, err := path.Match(pat, ""); err != nil {
				return fmt.Errorf("mirror %q: invalid include pattern %q: %w", m.Name, pat, err)
			}
		}
		m.Path = ExpandPath(m.Path)
	}
	return nil
}

// Target returns the tmux server the config selects.
func (c *Config) Target() tmuxctl.Target {
	return tmuxctl.Target{
		Binary:     c.Tmux.Binary,
		SocketName: c.Tmux.SocketName,
		SocketPath: ExpandPath(c.Tmux.SocketPath),
	}
}

// Path returns the config file location: $TELEPANE_CONFIG, else
// $XDG_CONFIG_HOME/telepane/config.toml, else ~/.config/telepane/config.toml.
func Path() string {
	if p := os.Getenv(EnvConfig); p != "" {
		return p
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "telepane", "config.toml")
}

// RuntimeDir returns the directory for runtime state such as the fleet cache:
// $TELEPANE_RUNTIME_DIR, else $XDG_RUNTIME_DIR/telepane, else the user cache
// directory's telepane folder (~/Library/Caches/telepane on macOS,
// ~/.cache/telepane on Linux). macOS has no XDG_RUNTIME_DIR, and the system
// temp dir cannot be used there: it depends on TMPDIR, which differs between a
// launchd service and an ssh session. Only if no cache directory can be found
// does it fall back to a per-user directory under the temp dir.
func RuntimeDir() string {
	if p := os.Getenv(EnvRuntimeDir); p != "" {
		return p
	}
	if base := os.Getenv("XDG_RUNTIME_DIR"); base != "" {
		return filepath.Join(base, "telepane")
	}
	if base, err := os.UserCacheDir(); err == nil && base != "" {
		return filepath.Join(base, "telepane")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("telepane-%d", os.Getuid()))
}

// ExpandPath expands a leading "~" and environment variables in p.
func ExpandPath(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	return os.ExpandEnv(p)
}
