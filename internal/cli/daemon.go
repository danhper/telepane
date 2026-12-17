package cli

import (
	"fmt"
	"log/slog"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/clipboard"
	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/server"
	"github.com/danhper/telepane/internal/tailnet"
)

func init() { register(newDaemonCmd) }

func newDaemonCmd() *cobra.Command {
	var (
		listen     string
		noAuth     bool
		socketName string
		socketPath string
	)
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the telepane daemon in the foreground",
		Long: `Serve this machine's tmux panes to your other machines over Tailscale, and
keep a cache of theirs. Usually run by the background service
('telepane service install').`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("tmux-socket-name") {
				cfg.Tmux.SocketName = socketName
			}
			if cmd.Flags().Changed("tmux-socket-path") {
				cfg.Tmux.SocketPath = socketPath
			}
			logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
			o := server.Options{
				Config:     cfg,
				Target:     cfg.Target(),
				ListenAddr: listen,
				NoAuth:     noAuth,
				Version:    Version,
				RuntimeDir: config.RuntimeDir(),
				Logger:     logger,
				Clipboard:  clipboard.OS(),
			}
			if !noAuth {
				bin := tailnet.FindBinary()
				if bin == "" {
					return fmt.Errorf("tailscale not found: install Tailscale, or use --insecure-no-auth with a loopback --listen for testing")
				}
				o.Network = tailnet.NewCLI(bin)
			}
			s, err := server.New(o)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			go func() {
				select {
				case <-s.Ready():
					logger.Info("listening", "addr", s.Addr().String())
				case <-ctx.Done():
				}
			}()
			return s.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "address to listen on, host:port (default: this machine's tailnet address)")
	cmd.Flags().BoolVar(&noAuth, "insecure-no-auth", false, "accept every caller; only allowed with a loopback --listen, for testing")
	cmd.Flags().StringVar(&socketName, "tmux-socket-name", "", "tmux socket name (-L), overrides the config")
	cmd.Flags().StringVar(&socketPath, "tmux-socket-path", "", "tmux socket path (-S), overrides the config")
	return cmd
}
