package cli

import (
	"fmt"
	"os"
	"strings"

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
			status := "not found, using defaults"
			if _, err := os.Stat(path); err == nil {
				status = "loaded"
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "config file:  %s (%s)\n", path, status)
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
			if target.Binary != "" {
				server += " (binary " + target.Binary + ")"
			}
			fmt.Fprintf(out, "tmux:         %s\n", server)
			fmt.Fprintf(out, "discover:     %v\n", cfg.Peers.Discover)
			for _, h := range cfg.Peers.Hosts {
				fmt.Fprintf(out, "peer:         %s\n", h)
			}
			if len(cfg.Peers.AllowUsers) > 0 {
				fmt.Fprintf(out, "allow users:  %s\n", strings.Join(cfg.Peers.AllowUsers, ", "))
			}
			if len(cfg.Peers.AllowTags) > 0 {
				fmt.Fprintf(out, "allow tags:   %s\n", strings.Join(cfg.Peers.AllowTags, ", "))
			}
			if len(cfg.Inventory.Options) > 0 {
				fmt.Fprintf(out, "pane options: %s\n", strings.Join(cfg.Inventory.Options, ", "))
			}
			for _, m := range cfg.Mirror {
				fmt.Fprintf(out, "mirror:       %s -> %s\n", m.Name, m.Path)
			}
			if n := cfg.Viewer.Scrollback; n > 0 {
				fmt.Fprintf(out, "scrollback:   %d lines\n", n)
			} else {
				fmt.Fprintf(out, "scrollback:   off\n")
			}
			fmt.Fprintf(out, "clipboard:    %s\n", cfg.Viewer.Clipboard)
			if len(cfg.Viewer.ImagePasteKeys) > 0 {
				fmt.Fprintf(out, "image paste:  %s\n", strings.Join(cfg.Viewer.ImagePasteKeys, ", "))
			} else {
				fmt.Fprintf(out, "image paste:  off\n")
			}
			fmt.Fprintf(out, "predict:      %s\n", cfg.Viewer.Predict)
			fmt.Fprintf(out, "notify:       route=%s, away_after=%s\n", cfg.Notify.Route, cfg.Notify.AwayAfter)
			if len(cfg.Notify.Command) > 0 {
				fmt.Fprintf(out, "notify cmd:   %s\n", strings.Join(cfg.Notify.Command, " "))
			}
			if h := cfg.Teleport.DefaultHost; h != "" {
				fmt.Fprintf(out, "teleport:     %s\n", h)
			}
			return nil
		},
	}
}
