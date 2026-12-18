package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/wire"
)

func init() { register(newCaptureCmd) }

func newCaptureCmd() *cobra.Command {
	var addr string
	var lines, history int
	var ansi bool
	cmd := &cobra.Command{
		Use:   "capture [--addr HOST:PORT] [--lines N] [--ansi] [--history N] TARGET",
		Short: "Print what a tmux pane shows",
		Long: "Print the visible rows of the pane TARGET (HOST:PANE, as for attach) through HOST's daemon,\n" +
			"one per line and without trailing blank rows. With --lines N only the last N rows are printed.\n" +
			"Use --ansi (-e) to preserve escape sequences and --history (-S) to include scrollback lines\n" +
			"(positive N for the last N history lines, negative for all history).",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTargets,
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
			rows, err := rpcclient.CapturePaneWithOptions(cmd.Context(), rpcOptions(daddr), wire.CapturePaneParams{
				Pane:    pane,
				Lines:   lines,
				ANSI:    ansi,
				History: history,
			})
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
	cmd.Flags().BoolVarP(&ansi, "ansi", "e", false, "preserve ANSI escape sequences (colors and attributes)")
	cmd.Flags().IntVarP(&history, "history", "S", 0, "include N scrollback history lines above the screen (negative for all)")
	return cmd
}
