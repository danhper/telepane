package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/tailnet"
	"github.com/danhper/telepane/internal/wire"
)

func init() { register(newNotifyCmd) }

// notifyTimeout bounds the whole command, so that a hook that calls it never
// waits long: a hung peer costs the daemon two seconds before it falls back
// to showing the notification here.
const notifyTimeout = 3500 * time.Millisecond

// localDaemonAddr finds the address of this machine's own daemon. A variable
// so that tests can point it at a test daemon.
var localDaemonAddr = defaultLocalDaemonAddr

// defaultLocalDaemonAddr is the configured listen address, else this
// machine's first tailnet IPv4 address, which is where the daemon listens.
func defaultLocalDaemonAddr(ctx context.Context, cfg *config.Config) (string, error) {
	if cfg.Listen.Addr != "" {
		return net.JoinHostPort(cfg.Listen.Addr, strconv.Itoa(cfg.Listen.Port)), nil
	}
	bin := tailnet.FindBinary()
	if bin == "" {
		return "", errors.New("tailscale not found, so this machine's daemon address is unknown")
	}
	self, err := tailnet.NewCLI(bin).Self(ctx)
	if err != nil {
		return "", fmt.Errorf("cannot find this machine's tailnet address: %w", err)
	}
	for _, a := range self.Addrs {
		if a.Is4() {
			return net.JoinHostPort(a.String(), strconv.Itoa(cfg.Listen.Port)), nil
		}
	}
	return "", errors.New("this machine has no tailnet IPv4 address")
}

func newNotifyCmd() *cobra.Command {
	var pane, key, title, addr string
	var local bool
	cmd := &cobra.Command{
		Use:   "notify [--pane %ID] [--key KEY] [--local] [--addr HOST:PORT] --title TITLE [BODY]",
		Short: "Show a notification on the machine you are using",
		Long: `Send a notification to this machine's daemon, which shows it on the machine
you used last (see notify.route in the config), once. Meant for hooks that run
inside a tmux pane, such as an agent's "needs your permission".

--pane names the pane the notification is about (default $TMUX_PANE): it is
not shown while you are looking at that pane. A repeat of the same --key within
30 seconds is dropped. With --local the notification is shown on this machine
and not routed.

Exits 0 when the notification was handled, and non-zero with a short message
when the daemon could not be reached or nothing could show it, so that a hook
can fall back to its own notifier.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if title == "" {
				return errors.New("--title is required")
			}
			if !cmd.Flags().Changed("pane") {
				pane = os.Getenv("TMUX_PANE")
			}
			if pane != "" && !strings.HasPrefix(pane, "%") {
				pane = "%" + pane
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), notifyTimeout)
			defer cancel()
			daddr := addr
			if daddr == "" {
				if daddr, err = localDaemonAddr(ctx, cfg); err != nil {
					return err
				}
			}
			p := wire.NotifyParams{Title: title, Pane: pane, Key: key, Route: !local}
			if len(args) == 1 {
				p.Body = args[0]
			}
			res, err := rpcclient.Notify(ctx, rpcOptions(daddr), p)
			if err != nil {
				return err
			}
			if res.Status != wire.NotifyDelivered {
				fmt.Fprintf(cmd.ErrOrStderr(), "notification %s\n", res.Status)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&title, "title", "", "notification title (required)")
	cmd.Flags().StringVar(&pane, "pane", "", "tmux pane the notification is about (default $TMUX_PANE)")
	cmd.Flags().StringVar(&key, "key", "", "drop a repeat of this key within 30 seconds")
	cmd.Flags().BoolVar(&local, "local", false, "show it on this machine, do not route")
	cmd.Flags().StringVar(&addr, "addr", "", "address of this machine's daemon HOST:PORT")
	return cmd
}
