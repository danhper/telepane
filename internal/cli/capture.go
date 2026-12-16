package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/rpcclient"
)

func init() { register(newCaptureCmd) }

func newCaptureCmd() *cobra.Command {
	var addr string
	var lines int
	cmd := &cobra.Command{
		Use:   "capture [--addr HOST:PORT] [--lines N] TARGET",
		Short: "Print what a tmux pane shows, as plain text",
		Long: "Print the visible rows of the pane TARGET (HOST:PANE, as for attach) through HOST's daemon,\n" +
			"one per line and without trailing blank rows. With --lines N only the last N rows are printed.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if lines < 0 {
				return fmt.Errorf("--lines must not be negative, got %d", lines)
			}
			host, pane, err := parseTarget(args[0], addr != "")
			if err != nil {
				return err
			}
			daddr, err := daemonAddr(addr, host)
			if err != nil {
				return err
			}
			rows, err := rpcclient.CapturePane(cmd.Context(), rpcOptions(daddr), pane, lines)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			for _, r := range rows {
				if _, err := fmt.Fprintln(out, r); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "daemon address HOST:PORT")
	cmd.Flags().IntVar(&lines, "lines", 0, "print only the last N rows (0 for all)")
	return cmd
}
