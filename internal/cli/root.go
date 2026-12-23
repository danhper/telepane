// Package cli defines the telepane command line. Each command lives in its own
// file and adds itself with register from an init function, so adding a
// command never means editing this file.
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
)

// Version is the build version, set at link time.
var Version = "dev"

// configPath is the value of the global --config flag.
var configPath string

var factories []func() *cobra.Command

// register adds a command to the root. Call it from init.
func register(f func() *cobra.Command) {
	factories = append(factories, f)
}

// loadConfig reads the config file selected by --config or the default path.
// An explicitly passed --config file must exist; the default path is optional.
func loadConfig() (*config.Config, error) {
	if configPath != "" {
		if _, err := os.Stat(configPath); err != nil {
			return nil, fmt.Errorf("config file %s: %w", configPath, err)
		}
	}
	return config.Load(configPath)
}

// NewRoot builds the root command with every registered command attached.
func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "telepane",
		Short: "Open tmux panes that run on your other machines as if they were local",
		Long: `telepane shows a tmux pane that runs on another machine inside a local
terminal, and lists the panes on all your machines. Machines reach each other
over Tailscale.

Config: ~/.config/telepane/config.toml ($TELEPANE_CONFIG). It is optional.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version,
	}
	root.PersistentFlags().StringVar(&configPath, "config", "", "path to config.toml")
	for _, f := range factories {
		root.AddCommand(f())
	}
	return root
}

// Execute runs the command line and returns the process exit code.
func Execute() int {
	if err := NewRoot().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "telepane:", err)
		return 1
	}
	return 0
}
