package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/service"
)

func init() { register(newServiceCmd) }

func newServiceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Run the telepane daemon as a background service",
		Long: `Install the telepane daemon as a per-user background service: a systemd user
unit on Linux, a launchd agent on macOS. The service runs the binary you
installed it with, so install again after moving the binary.`,
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "install",
			Short: "Install, enable and start the service (replaces an existing one)",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				m, err := newServiceManager(cmd)
				if err != nil {
					return err
				}
				m.ConfigPath = configPath
				if err := m.Install(); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "service started")
				return nil
			},
		},
		&cobra.Command{
			Use:   "uninstall",
			Short: "Stop and remove the service",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				m, err := newServiceManager(cmd)
				if err != nil {
					return err
				}
				if err := m.Uninstall(); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "service removed")
				return nil
			},
		},
		&cobra.Command{
			Use:   "restart",
			Short: "Restart the installed service",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				m, err := newServiceManager(cmd)
				if err != nil {
					return err
				}
				if err := m.Restart(); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "service restarted")
				return nil
			},
		},
		&cobra.Command{
			Use:   "status",
			Short: "Show whether the service is installed and running",
			Long:  "Show whether the service is installed and running. Exits non-zero when it is installed but not running.",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				m, err := newServiceManager(cmd)
				if err != nil {
					return err
				}
				st, err := m.Status()
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				if !st.Installed {
					fmt.Fprintf(out, "not installed (%s)\n", st.Path)
					return nil
				}
				state := "stopped"
				if st.Running {
					state = "running"
				}
				fmt.Fprintf(out, "%s: %s (%s)\n", state, st.Path, st.Detail)
				if !st.Running {
					return errors.New("service is installed but not running")
				}
				return nil
			},
		},
	)
	return cmd
}

func newServiceManager(cmd *cobra.Command) (*service.Manager, error) {
	m, err := service.New()
	if err != nil {
		return nil, err
	}
	m.Stdout = cmd.OutOrStdout()
	return m, nil
}
