package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
)

func init() { register(newConfigCmd) }

func newConfigCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "config",
		Short: "Show the configuration in effect and where it comes from",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			path := configPath
			if path == "" {
				path = config.Path()
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "config file:  %s\n", path)
			fmt.Fprintf(out, "runtime dir:  %s\n", config.RuntimeDir())
			addr := cfg.Listen.Addr
			if addr == "" {
				addr = "<tailnet address>"
			}
			fmt.Fprintf(out, "listen:       %s:%d\n", addr, cfg.Listen.Port)
			target := cfg.Target()
			server := "default server"
			switch {
			case target.SocketPath != "":
				server = "socket " + target.SocketPath
			case target.SocketName != "":
				server = "socket name " + target.SocketName
			}
			fmt.Fprintf(out, "tmux:         %s\n", server)
			fmt.Fprintf(out, "discover:     %v\n", cfg.Peers.Discover)
			for _, h := range cfg.Peers.Hosts {
				fmt.Fprintf(out, "peer:         %s\n", h)
			}
			for _, m := range cfg.Mirror {
				fmt.Fprintf(out, "mirror:       %s -> %s\n", m.Name, m.Path)
			}
			if n := cfg.Viewer.Scrollback; n > 0 {
				fmt.Fprintf(out, "scrollback:   %d lines\n", n)
			} else {
				fmt.Fprintf(out, "scrollback:   off\n")
			}
			if h := cfg.Teleport.DefaultHost; h != "" {
				fmt.Fprintf(out, "teleport:     %s\n", h)
			}
			return nil
		},
	}
}
