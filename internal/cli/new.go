package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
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

type newFlags struct {
	host, dir, name, session, addr string
	env                            []string
	noOpen, pick, popup            bool
}

func newNewCmd() *cobra.Command {
	var f newFlags
	cmd := &cobra.Command{
		Use:   "new [--host HOST | --pick | --popup] [--dir DIR] [--name NAME] [--session SESSION] [--env K=V ...] [--no-open] [-- COMMAND ARGS...]",
		Short: "Start a window on another machine and show it here",
		Long: `Create a tmux window on HOST, running COMMAND (the remote default shell when
omitted), and print its pane as HOST:%N. Unless --no-open is given, it is then
opened like 'telepane open' does.

With --pick, choose HOST interactively; with --popup, open a tmux popup on the
invoking client to choose HOST (for a tmux keybinding such as
'bind-key N run-shell -b "telepane new --popup"'). Combining --host HOST with
--pick or --popup pre-selects HOST.

--dir must be an absolute path on HOST. The window goes to --session, else the
most recently active session on HOST.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var command []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				command = args[dash:]
			} else if len(args) > 0 {
				return fmt.Errorf("unexpected argument %q: put the command after --", args[0])
			}
			return runNew(cmd, f, command)
		},
	}
	cmd.Flags().StringVar(&f.host, "host", "", "the machine to create the window on (or pre-select with --pick / --popup)")
	_ = cmd.RegisterFlagCompletionFunc("host", completeHosts(false))
	cmd.Flags().StringVar(&f.dir, "dir", "", "absolute working directory on HOST")
	cmd.Flags().StringVar(&f.name, "name", "", "window name")
	cmd.Flags().StringVar(&f.session, "session", "", "tmux session on HOST")
	cmd.Flags().StringArrayVar(&f.env, "env", nil, "environment variable K=V for the command (repeatable)")
	cmd.Flags().BoolVar(&f.noOpen, "no-open", false, "do not open the new pane locally")
	cmd.Flags().StringVar(&f.addr, "addr", "", "daemon address HOST:PORT")
	cmd.Flags().BoolVar(&f.pick, "pick", false, "choose the machine interactively")
	cmd.Flags().BoolVar(&f.popup, "popup", false, "open a tmux popup to choose the machine")
	return cmd
}

func runNew(cmd *cobra.Command, f newFlags, command []string) error {
	switch {
	case f.popup && f.addr != "":
		return errors.New("--popup cannot be used with --addr")
	case f.pick && f.addr != "":
		return errors.New("--pick cannot be used with --addr")
	}
	if f.dir != "" && !filepath.IsAbs(f.dir) {
		if f.host != "" {
			return fmt.Errorf("--dir %q must be an absolute path on %s", f.dir, f.host)
		}
		return fmt.Errorf("--dir %q must be an absolute path on the host", f.dir)
	}
	envMap := map[string]string{}
	for _, kv := range f.env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return fmt.Errorf("--env %q: want K=V", kv)
		}
		envMap[k] = v
	}
	if len(envMap) == 0 {
		envMap = nil
	}
	if f.popup {
		return runNewPopup(cmd.Context(), f, command)
	}
	if !f.pick && f.host == "" {
		return errors.New("--host is required (or use --pick / --popup)")
	}
	// Open needs a local tmux; fail before prompting or creating anything remote.
	var local *localTmux
	if !f.noOpen {
		var ok bool
		var err error
		if local, ok, err = localTmuxFromEnv(); err != nil {
			return err
		} else if !ok {
			return errors.New("not inside tmux: use --no-open to only create the remote window")
		}
	}
	if f.pick {
		cached, _ := (&fleet.Cache{Dir: config.RuntimeDir()}).ReadHosts()
		choices := newHostChoices(shortLocalHostname(), f.host, cached)
		if len(choices) == 0 {
			return errors.New("no other hosts available (is the daemon running? see 'telepane hosts')")
		}
		action := "open"
		if f.noOpen {
			action = "create"
		}
		chosen, ok, err := pickHost(cmd.InOrStdin(), cmd.ErrOrStderr(), hostPickerPrompt{
			Header: "New window on:",
			Action: action,
		}, choices)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		f.host = chosen
		fmt.Fprintf(cmd.ErrOrStderr(), "telepane: creating window on %s...\n", f.host)
	}
	daddr, err := daemonAddr(f.addr, f.host)
	if err != nil {
		return err
	}
	res, err := rpcclient.NewWindow(cmd.Context(), rpcOptions(daddr), wire.NewWindowParams{
		Dir: f.dir, Name: f.name, Command: command, Session: f.session, Env: envMap,
	})
	if err != nil {
		return err
	}
	target := strings.ToLower(f.host) + ":" + res.Pane
	fmt.Fprintln(cmd.OutOrStdout(), target)
	if f.noOpen {
		return nil
	}
	_, err = openWindow(cmd.Context(), local, target, f.addr, f.name, true, false, -1)
	return err
}

// newHostChoices builds the ordered list of remote hosts for `telepane new`.
// Connected hosts come before offline ones; when preferred is set it is placed
// first and marked as the default.
func newHostChoices(localHost, preferred string, cached []fleet.HostFile) []hostChoice {
	return buildHostChoices(localHost, "", localHost, preferred, cached)
}

// runNewPopup opens a tmux popup on the invoking client running
// `telepane new --pick` with the same options and command.
func runNewPopup(ctx context.Context, f newFlags, command []string) error {
	local, ok, err := localTmuxFromEnv()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("--popup requires tmux")
	}

	client, _, err := findPopupClient(ctx, local, "")
	if err != nil {
		return err
	}
	if client == "" {
		return errors.New("no attached tmux client for --popup")
	}

	exe, err := telepaneExecutable()
	if err != nil {
		return err
	}
	argv := buildNewPopupCommand(exe, configPath, f, command)
	return launchTmuxPopup(ctx, local, client, " New window ", argv)
}

func buildNewPopupCommand(exe, cfgPath string, f newFlags, command []string) []string {
	argv := []string{exe}
	if cfgPath != "" {
		argv = append(argv, "--config", cfgPath)
	}
	argv = append(argv, "new", "--pick")
	if f.host != "" {
		argv = append(argv, "--host", f.host)
	}
	if f.dir != "" {
		argv = append(argv, "--dir", f.dir)
	}
	if f.name != "" {
		argv = append(argv, "--name", f.name)
	}
	if f.session != "" {
		argv = append(argv, "--session", f.session)
	}
	for _, kv := range f.env {
		argv = append(argv, "--env", kv)
	}
	if f.noOpen {
		argv = append(argv, "--no-open")
	}
	if len(command) > 0 {
		argv = append(argv, "--")
		argv = append(argv, command...)
	}
	return argv
}
