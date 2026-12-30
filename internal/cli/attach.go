package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/clipboard"
	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/viewer"
	"github.com/danhper/telepane/internal/wire"
)

func init() { register(newAttachCmd) }

func newAttachCmd() *cobra.Command {
	var addr, logFile, predict string
	var readOnly bool
	scrollback := -1
	cmd := &cobra.Command{
		Use:   "attach [--addr HOST:PORT] [--read-only] [--scrollback LINES] [--predict MODE] [--log-file PATH] TARGET",
		Short: "Show a tmux pane from another machine in this terminal",
		Long: `Show a tmux pane that runs on another machine in this terminal and send
your keystrokes to it.

TARGET is HOST:PANE, for example duvel:%12 (duvel:12 works too), or just PANE
together with --addr. The daemon's address is --addr, else the address the
fleet cache records for HOST, else HOST on the configured port.

The pane's history is kept in this terminal's scrollback, so scrolling back
works as for a local program and needs no round trip. --scrollback sets how
many lines (default: viewer.scrollback in the config, 10000); in tmux it is
never more than the pane's history-limit. With 0 the viewer stays on the
terminal's alternate screen and leaves the scrollback alone. Clearing the
history on the remote, resizing and reconnecting replace what this terminal's
scrollback holds.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTargets,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("scrollback") && (scrollback < 0 || scrollback > config.MaxScrollback) {
				return fmt.Errorf("--scrollback %d is not between 0 and %d", scrollback, config.MaxScrollback)
			}
			if cmd.Flags().Changed("predict") {
				if _, err := parsePredictMode(predict); err != nil {
					return fmt.Errorf("--predict %w", err)
				}
			}
			return runAttach(cmd, args[0], addr, readOnly, scrollback, predict, logFile)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "daemon address HOST:PORT")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "watch only: send no input and never resize the pane")
	cmd.Flags().IntVar(&scrollback, "scrollback", -1, "lines of the pane's history to keep in this terminal's scrollback (0: none)")
	cmd.Flags().StringVar(&predict, "predict", "", "speculative local echo: adaptive, always, or never")
	cmd.Flags().StringVar(&logFile, "log-file", "", "append viewer debug logs to this file")
	return cmd
}

// runAttach is `telepane attach`; `telepane open` runs it too when it is not
// inside tmux. A negative scrollback means the configured number of lines; an
// empty predict uses the configured viewer.predict mode.
func runAttach(cmd *cobra.Command, target, addr string, readOnly bool, scrollback int, predict, logFile string) error {
	in, ok := cmd.InOrStdin().(*os.File)
	if !ok {
		return errors.New("attach needs an interactive terminal: stdin is not a terminal")
	}
	host, pane, err := parseTarget(target, addr != "")
	if err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	daddr := resolveAddr(addr, host, config.RuntimeDir(), cfg.Listen.Port)
	label := host
	if label == "" {
		label = daddr
	}
	var logger *slog.Logger
	if logFile != "" {
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("open --log-file %s: %w", logFile, err)
		}
		defer f.Close()
		logger = slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	if scrollback < 0 {
		scrollback = cfg.Viewer.Scrollback
	}
	if predict == "" {
		predict = cfg.Viewer.Predict
	}
	predictMode, err := parsePredictMode(predict)
	if err != nil {
		return err
	}
	scrollback, inTmux := terminalScrollback(cmd.Context(), scrollback)
	out, ok := cmd.OutOrStdout().(*os.File)
	if !ok {
		out = os.Stdout
	}
	t, err := viewer.OSTerminal(in, out)
	if err != nil {
		return fmt.Errorf("attach needs an interactive terminal: %w", err)
	}
	if c, ok := t.(io.Closer); ok {
		defer c.Close()
	}

	// Raw mode clears ISIG, so keyboard Ctrl-C arrives as byte 0x03 and still
	// reaches the remote program. Trapping SIGINT here only handles external
	// signals (such as kill -INT) so the terminal is restored on exit.
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	hostname, _ := os.Hostname()
	hostname, _, _ = strings.Cut(hostname, ".")
	o := viewer.Options{
		Addr: daddr, Pane: pane, Label: label, ReadOnly: readOnly,
		Scrollback: scrollback, ClearSaves: inTmux, Predict: predictMode,
		Host: hostname, Version: Version, Term: t, Logger: logger,
	}
	if err := clipboardOptions(&o, cfg.Viewer); err != nil {
		return err
	}
	// Mark the local tmux pane with the remote target while attached so that
	// commands like `telepane teleport` know which remote pane it shows.
	if local, ok, err := localTmuxFromEnv(); err == nil && ok {
		if tmuxPane := os.Getenv("TMUX_PANE"); tmuxPane != "" {
			key := canonicalTarget(host, addr, pane)
			setCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, _ = local.target.Run(setCtx, "set-option", "-p", "-t", tmuxPane, targetOption, key)
			cancel()
			defer func() {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, _ = local.target.Run(cleanCtx, "set-option", "-pu", "-t", tmuxPane, targetOption)
			}()
		}
	}
	msg, err := viewer.Run(ctx, o)
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "telepane: "+msg)
	return nil
}

// terminalScrollback adapts the wanted scrollback to the terminal. When the
// terminal is a tmux pane, which $TMUX and $TMUX_PANE say, lines is capped at
// the pane's history-limit: tmux would drop the rest, and they would have
// crossed the network for nothing. inTmux also tells the viewer how the
// terminal behaves when its screen is erased.
func terminalScrollback(ctx context.Context, lines int) (capped int, inTmux bool) {
	l, ok, err := localTmuxFromEnv()
	pane := os.Getenv("TMUX_PANE")
	if err != nil || !ok || pane == "" {
		return lines, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := l.target.Run(ctx, "display-message", "-p", "-t", pane, "#{history_limit}")
	if err != nil {
		return lines, true
	}
	if n, err := strconv.Atoi(strings.TrimSpace(out)); err == nil && n >= 0 && n < lines {
		lines = n
	}
	return lines, true
}

// daemonAddr resolves the address of host's daemon (see resolveAddr), reading
// the configured port. attach, open, new and kill all go through it.
func daemonAddr(explicit, host string) (string, error) {
	cfg, err := loadConfig()
	if err != nil {
		return "", err
	}
	return resolveAddr(explicit, host, config.RuntimeDir(), cfg.Listen.Port), nil
}

// parseTarget splits TARGET into a host (empty when TARGET is just a pane) and
// a pane id such as "%12". A bare pane needs an explicit address.
func parseTarget(target string, haveAddr bool) (host, pane string, err error) {
	bad := fmt.Errorf("invalid target %q: want HOST:PANE (for example duvel:%%12) or PANE with --addr", target)
	h, p := "", target
	if i := strings.LastIndexByte(target, ':'); i >= 0 {
		h, p = target[:i], target[i+1:]
		if h == "" {
			return "", "", bad
		}
	}
	p = strings.TrimPrefix(p, "%")
	if n, err := strconv.Atoi(p); err != nil || n < 0 || p != strconv.Itoa(n) {
		return "", "", bad
	}
	if h == "" && !haveAddr {
		return "", "", fmt.Errorf("target %q names no host: use HOST:PANE or pass --addr", target)
	}
	return h, "%" + p, nil
}

// resolveAddr picks the daemon address: the explicit one, else the one the
// fleet cache recorded for host, else host on the configured port.
func resolveAddr(explicit, host, runtimeDir string, port int) string {
	if explicit != "" {
		return explicit
	}
	hosts, _ := (&fleet.Cache{Dir: runtimeDir}).ReadHosts()
	for _, h := range hosts {
		if strings.EqualFold(h.Host, host) && h.Addr != "" {
			return h.Addr
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// clipboardOptions sets up where remote copies go and image paste, from the
// viewer config (see config.Viewer).
func clipboardOptions(o *viewer.Options, cfg config.Viewer) error {
	sys := clipboard.OS()
	local, inTmux, err := localTmuxFromEnv()
	if err != nil {
		inTmux = false
	}
	var sinks multiSink
	switch cfg.Clipboard {
	case config.ClipboardAuto:
		if inTmux {
			sinks = append(sinks, clipboard.TmuxBuffer{Target: local.target})
		}
		if sys.CanSetText() {
			sinks = append(sinks, sys)
		}
		o.CopyOSC52 = len(sinks) == 0
	case config.ClipboardTmux:
		if inTmux {
			sinks = append(sinks, clipboard.TmuxBuffer{Target: local.target})
		}
	case config.ClipboardOSC52:
		o.CopyOSC52 = true
	}
	if len(sinks) > 0 {
		o.Copy = sinks
	}

	for _, name := range cfg.ImagePasteKeys {
		enc, err := config.KeyEncodings(name)
		if err != nil {
			return err
		}
		o.PasteKeys = append(o.PasteKeys, enc...)
	}
	if len(o.PasteKeys) > 0 && !o.ReadOnly {
		o.Images = sys
		ro := rpcclient.Options{Addr: o.Addr, Host: o.Host, Version: o.Version}
		o.PutImage = func(ctx context.Context, png []byte) (*wire.PutImageResult, error) {
			return rpcclient.PutImage(ctx, ro, png)
		}
	}
	return nil
}

// parsePredictMode maps a config or flag value to a viewer.PredictMode.
func parsePredictMode(s string) (viewer.PredictMode, error) {
	switch s {
	case "", config.PredictAdaptive:
		return viewer.PredictAdaptive, nil
	case config.PredictAlways:
		return viewer.PredictAlways, nil
	case config.PredictNever:
		return viewer.PredictNever, nil
	default:
		return viewer.PredictNever, fmt.Errorf("%q is not one of adaptive, always, never", s)
	}
}

// multiSink sets every clipboard it holds.
type multiSink []viewer.TextSink

func (m multiSink) SetText(ctx context.Context, text []byte) error {
	var errs []error
	for _, s := range m {
		errs = append(errs, s.SetText(ctx, text))
	}
	return errors.Join(errs...)
}
