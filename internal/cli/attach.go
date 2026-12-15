package cli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/viewer"
)

func init() { register(newAttachCmd) }

func newAttachCmd() *cobra.Command {
	var addr string
	var readOnly bool
	cmd := &cobra.Command{
		Use:   "attach [--addr HOST:PORT] [--read-only] TARGET",
		Short: "Show a tmux pane from another machine in this terminal",
		Long: `Show a tmux pane that runs on another machine in this terminal and send
your keystrokes to it.

TARGET is HOST:PANE, for example duvel:%12 (duvel:12 works too), or just PANE
together with --addr. The daemon's address is --addr, else the address the
fleet cache records for HOST, else HOST on the configured port.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAttach(cmd, args[0], addr, readOnly)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "daemon address HOST:PORT")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "watch only: send no input and never resize the pane")
	return cmd
}

// runAttach is `telepane attach`; `telepane open` runs it too when it is not
// inside tmux.
func runAttach(cmd *cobra.Command, target, addr string, readOnly bool) error {
	in, ok := cmd.InOrStdin().(*os.File)
	if !ok {
		return errors.New("attach needs an interactive terminal: stdin is not a terminal")
	}
	host, pane, err := parseTarget(target, addr != "")
	if err != nil {
		return err
	}
	daddr, err := daemonAddr(addr, host)
	if err != nil {
		return err
	}
	label := host
	if label == "" {
		label = daddr
	}
	out, ok := cmd.OutOrStdout().(*os.File)
	if !ok {
		out = os.Stdout
	}
	t, err := viewer.OSTerminal(in, out)
	if err != nil {
		return errors.New("attach needs an interactive terminal: stdin is not a terminal")
	}
	if c, ok := t.(io.Closer); ok {
		defer c.Close()
	}

	// Not SIGINT: Ctrl-C must reach the remote program as a byte,
	// which raw mode ensures.
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	hostname, _ := os.Hostname()
	hostname, _, _ = strings.Cut(hostname, ".")
	msg, err := viewer.Run(ctx, viewer.Options{
		Addr: daddr, Pane: pane, Label: label, ReadOnly: readOnly,
		Host: hostname, Version: Version, Term: t,
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "telepane: "+msg)
	return nil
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
