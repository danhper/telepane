package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"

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
			Use:   "start",
			Short: "Start the installed service",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				m, err := newServiceManager(cmd)
				if err != nil {
					return err
				}
				if err := m.Start(); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "service started")
				return nil
			},
		},
		&cobra.Command{
			Use:   "stop",
			Short: "Stop the installed service",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				m, err := newServiceManager(cmd)
				if err != nil {
					return err
				}
				if err := m.Stop(); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "service stopped")
				return nil
			},
		},
		newServiceLogsCmd(),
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

func newServiceLogsCmd() *cobra.Command {
	var lines int
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [-n LINES] [-f]",
		Short: "Show recent logs from the background service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := newServiceManager(cmd)
			if err != nil {
				return err
			}
			if lines <= 0 {
				lines = 50
			}
			var c *exec.Cmd
			if runtime.GOOS == "darwin" {
				logPath := m.LogPath()
				if _, err := os.Stat(logPath); err != nil {
					return fmt.Errorf("no service log at %s: %w", logPath, err)
				}
				args := []string{"-n", strconv.Itoa(lines)}
				if follow {
					args = append(args, "-f")
				}
				args = append(args, logPath)
				c = exec.CommandContext(cmd.Context(), "tail", args...)
			} else {
				args := []string{"--user", "-u", service.Unit, "-n", strconv.Itoa(lines), "--no-pager"}
				if follow {
					args = append(args, "-f")
				}
				c = exec.CommandContext(cmd.Context(), "journalctl", args...)
			}
			c.Stdout = cmd.OutOrStdout()
			c.Stderr = cmd.ErrOrStderr()
			return c.Run()
		},
	}
	cmd.Flags().IntVarP(&lines, "lines", "n", 50, "number of lines to show")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow log output")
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
