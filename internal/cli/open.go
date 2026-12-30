package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/tmuxctl"
)

func init() { register(newOpenCmd) }

// targetOption is the window option that records which remote pane a local
// window shows. open finds existing windows by it.
const targetOption = "@telepane_target"

// viewerExecutable, when set, replaces the telepane binary that new windows
// run. Tests point it at a stub so they do not need a real terminal.
var viewerExecutable string

func newOpenCmd() *cobra.Command {
	var addr, name string
	var printOnly, readOnly bool
	scrollback := -1
	cmd := &cobra.Command{
		Use:   "open [--addr HOST:PORT] [--name NAME] [--read-only] [--scrollback LINES] [--print] TARGET",
		Short: "Show a remote pane in a window of the local tmux, or focus the one that does",
		Long: `Show a tmux pane from another machine in this terminal.

Inside tmux, open looks for a window of this tmux server that already shows
TARGET and focuses it, otherwise it creates a window that runs 'telepane attach'.
The window closes when the viewer exits. Outside tmux, open is 'telepane attach'.

TARGET is HOST:PANE, as for attach. --print only prints the window id and leaves
the focus alone.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTargets,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("scrollback") && (scrollback < 0 || scrollback > config.MaxScrollback) {
				return fmt.Errorf("--scrollback %d is not between 0 and %d", scrollback, config.MaxScrollback)
			}
			local, ok, err := localTmuxFromEnv()
			if err != nil {
				return err
			}
			if !ok {
				return runAttach(cmd, args[0], addr, readOnly, scrollback, "", "")
			}
			win, err := openWindow(cmd.Context(), local, args[0], addr, name, !printOnly, readOnly, scrollback)
			if err != nil {
				return err
			}
			if printOnly {
				fmt.Fprintln(cmd.OutOrStdout(), win)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "daemon address HOST:PORT")
	cmd.Flags().StringVar(&name, "name", "", "window name (the host is appended)")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "watch only: send no input and never resize the pane")
	cmd.Flags().IntVar(&scrollback, "scrollback", -1, "lines of the pane's history to keep in this terminal's scrollback (0: none)")
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the local window id and do not change focus")
	return cmd
}

// localTmux is the tmux server a command runs inside, as named by $TMUX.
type localTmux struct {
	target tmuxctl.Target
	// session is the id ("$3") of the session the command runs in, or "".
	session string
}

// localTmuxFromEnv reads $TMUX and $TMUX_PANE. ok is false outside tmux. The
// server is always an explicit socket, never the default one.
func localTmuxFromEnv() (l *localTmux, ok bool, err error) {
	env := os.Getenv("TMUX")
	if env == "" {
		return nil, false, nil
	}
	parts := strings.Split(env, ",")
	if parts[0] == "" {
		return nil, false, fmt.Errorf("cannot read the tmux socket from $TMUX=%q", env)
	}
	l = &localTmux{target: tmuxctl.Target{SocketPath: parts[0]}}
	if len(parts) >= 3 {
		if n, err := strconv.Atoi(parts[2]); err == nil && n >= 0 {
			l.session = "$" + parts[2]
		}
	}
	return l, true, nil
}

// resolveSession finds the session of the invoking pane, which can differ from
// the one $TMUX names (that is the session the client was in when the server
// started the pane's shell).
func (l *localTmux) resolveSession(ctx context.Context) string {
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		out, err := l.target.Run(ctx, "display-message", "-p", "-t", pane, "#{session_id}")
		if err == nil && strings.HasPrefix(out, "$") {
			return out
		}
	}
	return l.session
}

// openWindow makes sure a local window shows the target and returns its id.
// With focus it also brings that window in front of the invoking client.
func openWindow(ctx context.Context, l *localTmux, target, addr, name string, focus, readOnly bool, scrollback int) (string, error) {
	host, pane, err := parseTarget(target, addr != "")
	if err != nil {
		return "", err
	}
	key := canonicalTarget(host, addr, pane)
	session := l.resolveSession(ctx)

	win, err := l.findWindow(ctx, key)
	if err != nil {
		return "", err
	}
	if win == "" {
		win, err = l.createWindow(ctx, session, key, host, pane, addr, name, readOnly, scrollback)
		if err != nil {
			return "", err
		}
	}
	if focus {
		if err := l.focus(ctx, session, win); err != nil {
			return win, err
		}
	}
	return win, nil
}

// canonicalTarget is the string stored in @telepane_target: host:%N, or
// addr:%N when the target names no host.
func canonicalTarget(host, addr, pane string) string {
	if host == "" {
		host = addr
	}
	return strings.ToLower(host) + ":" + pane
}

func (l *localTmux) findWindow(ctx context.Context, key string) (string, error) {
	out, err := l.target.Run(ctx, "list-windows", "-a", "-F", "#{window_id} #{"+targetOption+"}")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		id, val, _ := strings.Cut(line, " ")
		if val == key && id != "" {
			return id, nil
		}
	}
	return "", nil
}

func (l *localTmux) createWindow(ctx context.Context, session, key, host, pane, addr, name string, readOnly bool, scrollback int) (string, error) {
	exe := viewerExecutable
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return "", fmt.Errorf("find the telepane binary: %w", err)
		}
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
	}
	argv := []string{exe}
	if configPath != "" {
		argv = append(argv, "--config", configPath)
	}
	argv = append(argv, "attach")
	if addr != "" {
		argv = append(argv, "--addr", addr)
	}
	if readOnly {
		argv = append(argv, "--read-only")
	}
	if scrollback >= 0 {
		argv = append(argv, "--scrollback", strconv.Itoa(scrollback))
	}
	attachTarget := pane
	if host != "" {
		attachTarget = host + ":" + pane
	}
	argv = append(argv, "--", attachTarget)

	args := []string{"new-window", "-d", "-P", "-F", "#{window_id}", "-n", windowName(name, host, pane, addr)}
	if session != "" {
		args = append(args, "-t", session+":")
	}
	for _, k := range []string{config.EnvConfig, config.EnvRuntimeDir} {
		if v, ok := os.LookupEnv(k); ok {
			args = append(args, "-e", k+"="+v)
		}
	}
	args = append(args, "--")
	args = append(args, argv...)
	win, err := l.target.Run(ctx, args...)
	if err != nil {
		return "", err
	}
	if _, err := l.target.Run(ctx, "set-option", "-w", "-t", win, targetOption, key); err != nil {
		return win, err
	}
	return win, nil
}

// windowName is "<what>@<host>": what is the given name, else the remote pane's
// title or command from the fleet cache, else the pane id.
func windowName(name, host, pane, addr string) string {
	what := name
	if what == "" {
		what = cachedPaneLabel(host, pane)
	}
	if what == "" {
		what = pane
	}
	what = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, what)
	if r := []rune(what); len(r) > 24 {
		what = string(r[:23]) + "…"
	}
	if host == "" {
		host = addr
	}
	return what + "@" + host
}

func cachedPaneLabel(host, pane string) string {
	if host == "" {
		return ""
	}
	hosts, _ := (&fleet.Cache{Dir: config.RuntimeDir()}).ReadHosts()
	for _, h := range hosts {
		if !strings.EqualFold(h.Host, host) {
			continue
		}
		for _, p := range h.Panes {
			if p.ID == pane {
				if t := strings.TrimSpace(p.Title); t != "" {
					return t
				}
				return strings.TrimSpace(p.Command)
			}
		}
	}
	return ""
}

// focus selects the window and, if the invoking client looks at another
// session, switches that client (and no other) to the window's session.
func (l *localTmux) focus(ctx context.Context, session, win string) error {
	winSession, err := l.target.Run(ctx, "display-message", "-p", "-t", win, "#{session_id}")
	if err != nil {
		return err
	}
	if _, err := l.target.Run(ctx, "select-window", "-t", win); err != nil {
		return err
	}
	if session == "" || winSession == session {
		return nil
	}
	client, err := l.invokingClient(ctx, session)
	if err != nil || client == "" {
		return err
	}
	_, err = l.target.Run(ctx, "switch-client", "-c", client, "-t", winSession)
	return err
}

// invokingClient picks the client of session that was most recently active:
// the one whose keypress ran this command.
func (l *localTmux) invokingClient(ctx context.Context, session string) (string, error) {
	c, _, err := l.invokingClientPane(ctx, session)
	return c, err
}

// invokingClientPane returns the most recently active regular client and its
// active pane. An empty session searches every session on the server.
func (l *localTmux) invokingClientPane(ctx context.Context, session string) (client, pane string, err error) {
	args := []string{"list-clients"}
	if session != "" {
		args = append(args, "-t", session)
	}
	args = append(args, "-F", "#{client_control_mode}\t#{client_activity}\t#{client_name}\t#{pane_id}")
	out, err := l.target.Run(ctx, args...)
	if err != nil {
		return "", "", err
	}
	var bestT int64 = -1
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.SplitN(line, "\t", 4)
		if len(f) != 4 || f[0] != "0" {
			continue
		}
		if t, err := strconv.ParseInt(f[1], 10, 64); err == nil && t > bestT {
			bestT, client, pane = t, f[2], f[3]
		}
	}
	return client, pane, nil
}
