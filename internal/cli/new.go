package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/wire"
)

func init() { register(newNewCmd) }

// rpcOptions says how to introduce this process to a daemon.
func rpcOptions(addr string) rpcclient.Options {
	return rpcclient.Options{Addr: addr, Host: shortLocalHostname(), Version: Version}
}

func shortLocalHostname() string {
	h, _ := os.Hostname()
	h, _, _ = strings.Cut(h, ".")
	return h
}

func newNewCmd() *cobra.Command {
	var host, dir, name, session, addr string
	var env []string
	var noOpen bool
	cmd := &cobra.Command{
		Use:   "new --host HOST [--dir DIR] [--name NAME] [--session SESSION] [--env K=V ...] [--no-open] [-- COMMAND ARGS...]",
		Short: "Start a window on another machine and show it here",
		Long: `Create a tmux window on HOST, running COMMAND (the remote default shell when
omitted), and print its pane as HOST:%N. Unless --no-open is given, it is then
opened like 'telepane open' does.

--dir must be an absolute path on HOST. The window goes to --session, else the
most recently active session on HOST.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if host == "" {
				return errors.New("--host is required")
			}
			var command []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				command = args[dash:]
			} else if len(args) > 0 {
				return fmt.Errorf("unexpected argument %q: put the command after --", args[0])
			}
			if dir != "" && !filepath.IsAbs(dir) {
				return fmt.Errorf("--dir %q must be an absolute path on %s", dir, host)
			}
			envMap := map[string]string{}
			for _, kv := range env {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return fmt.Errorf("--env %q: want K=V", kv)
				}
				envMap[k] = v
			}
			if len(envMap) == 0 {
				envMap = nil
			}
			// Open needs a local tmux; fail before creating anything remote.
			var local *localTmux
			if !noOpen {
				var ok bool
				var err error
				if local, ok, err = localTmuxFromEnv(); err != nil {
					return err
				} else if !ok {
					return errors.New("not inside tmux: use --no-open to only create the remote window")
				}
			}
			daddr, err := daemonAddr(addr, host)
			if err != nil {
				return err
			}
			res, err := rpcclient.NewWindow(cmd.Context(), rpcOptions(daddr), wire.NewWindowParams{
				Dir: dir, Name: name, Command: command, Session: session, Env: envMap,
			})
			if err != nil {
				return err
			}
			target := strings.ToLower(host) + ":" + res.Pane
			fmt.Fprintln(cmd.OutOrStdout(), target)
			if noOpen {
				return nil
			}
			_, err = openWindow(cmd.Context(), local, target, addr, name, true, false, -1)
			return err
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "the machine to create the window on")
	_ = cmd.RegisterFlagCompletionFunc("host", completeHosts(false))
	cmd.Flags().StringVar(&dir, "dir", "", "absolute working directory on HOST")
	cmd.Flags().StringVar(&name, "name", "", "window name")
	cmd.Flags().StringVar(&session, "session", "", "tmux session on HOST")
	cmd.Flags().StringArrayVar(&env, "env", nil, "environment variable K=V for the command (repeatable)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "do not open the new pane locally")
	cmd.Flags().StringVar(&addr, "addr", "", "daemon address HOST:PORT")
	return cmd
}
