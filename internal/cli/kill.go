package cli

import (
	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/rpcclient"
)

func init() { register(newKillCmd) }

func newKillCmd() *cobra.Command {
	var addr string
	cmd := &cobra.Command{
		Use:               "kill [--addr HOST:PORT] TARGET",
		Short:             "Kill a tmux pane on another machine",
		Long:              "Kill the pane TARGET (HOST:PANE, as for attach) through HOST's daemon.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTargets,
		RunE: func(cmd *cobra.Command, args []string) error {
			host, pane, err := parseTarget(args[0], addr != "")
			if err != nil {
				return err
			}
			daddr, err := daemonAddr(addr, host)
			if err != nil {
				return err
			}
			return rpcclient.KillPane(cmd.Context(), rpcOptions(daddr), pane)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "daemon address HOST:PORT")
	return cmd
}
