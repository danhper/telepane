package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/wire"
)

func init() { register(newTeleportCmd) }

type teleportFlags struct {
	to, toAddr, addr, dir, session   string
	keep, closeSource, force, noOpen bool
	noHistory, replaceSession        bool
	pick, popup                      bool
}

func newTeleportCmd() *cobra.Command {
	var f teleportFlags
	cmd := &cobra.Command{
		Use:   "teleport [--to HOST | --pick | --popup] [--dir DIR] [--session SESSION] [--keep | --close] [--force] [--replace-session] [--no-history] [--no-open] [TARGET]",
		Short: "Move what runs in a pane to another machine",
		Long: `Recreate the program of the pane TARGET (HOST:PANE, or PANE for a pane of this
machine; the current pane when omitted) in a new tmux window on HOST, and print
the new pane as HOST:%N.

When TARGET is a local pane showing a remote pane (opened by 'telepane open',
'telepane attach', or a previous teleport), the remote pane it shows is moved
instead.

With --pick, choose HOST interactively; with --popup, open a tmux popup on the
active client to choose HOST (meant for a tmux keybinding such as
'bind-key T run-shell -b "telepane teleport --popup"'). Without --to,
teleport.default_host in the config is used, or pre-selected first in --pick
and --popup (unless --to names another host to pre-select).

Four kinds of pane can be moved: a shell that waits at its prompt, Claude Code,
Codex, and Antigravity (agy). A shell starts again in the same directory with
its scrollback. Agents resume their conversation.

When the pane works in a git repository, HOST must have a clone of it at the
same path (relative to the home directory when it is under it; --dir names
another place). A clean clone is put on the same branch and commit and gets
the pane's edits and untracked files, all unstaged. A dirty clone can be
reused if the branch, commit and work tree already match exactly. Its index
is left alone. Files that git ignores stay behind. Outside a repository
only the directory has to exist and no files are copied.

A pane of this machine then becomes a viewer of the new pane, so it stays
where it is on screen. A pane of another machine is killed and the new one is
opened here as 'telepane open' does (or focused when moved to this machine).
--close kills the pane in both cases, --keep leaves it as it is.

A pane is not moved while its agent is working, or while it has other
programs in it (background or suspended jobs), which would die with it:
--force moves it anyway. If the pane changes while it is being moved, it is
left running next to its copy.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) == 1 {
				target = args[0]
			}
			return runTeleport(cmd, target, f)
		},
	}
	cmd.Flags().StringVar(&f.to, "to", "", "the machine to move the pane to (or pre-select with --pick / --popup)")
	cmd.Flags().StringVar(&f.toAddr, "to-addr", "", "address HOST:PORT of the daemon to move the pane to")
	cmd.Flags().StringVar(&f.addr, "addr", "", "address HOST:PORT of the daemon that has the pane; with a TARGET that names no host, of this machine's daemon")
	cmd.Flags().StringVar(&f.dir, "dir", "", "absolute directory on HOST that stands for the pane's directory")
	cmd.Flags().StringVar(&f.session, "session", "", "tmux session on HOST")
	cmd.Flags().BoolVar(&f.keep, "keep", false, "leave the pane running where it is")
	cmd.Flags().BoolVar(&f.closeSource, "close", false, "kill the pane instead of turning it into a viewer")
	cmd.Flags().BoolVar(&f.force, "force", false, "move a pane whose agent is working or that runs other programs, which are lost")
	cmd.Flags().BoolVar(&f.replaceSession, "replace-session", false, "replace the agent's conversation on HOST when it differs from the pane's")
	cmd.Flags().BoolVar(&f.noHistory, "no-history", false, "leave the scrollback behind")
	cmd.Flags().BoolVar(&f.noOpen, "no-open", false, "do not open the new pane here")
	cmd.Flags().BoolVar(&f.pick, "pick", false, "choose the target machine interactively")
	cmd.Flags().BoolVar(&f.popup, "popup", false, "open a tmux popup to choose the target machine")
	return cmd
}

// teleportSource is the pane to move and how to reach its daemon.
type teleportSource struct {
	addr, pane string
	// host is the short name of the machine that owns pane, when known.
	host string
	// label names the pane for status messages and the host picker.
	label string
	// viewerPane is the local tmux pane id when target resolved through a
	// viewer pane's @telepane_target.
	viewerPane string
	// local reports that the pane is on this machine.
	local bool
	// self reports that this command runs in the pane.
	self bool
}

func resolveTeleportSource(ctx context.Context, target string, f teleportFlags) (*teleportSource, error) {
	src := &teleportSource{}
	host := ""
	switch {
	case target == "":
		if src.pane = os.Getenv("TMUX_PANE"); src.pane == "" {
			if local, ok, err := localTmuxFromEnv(); err == nil && ok {
				if _, pane, err := local.invokingClientPane(ctx, ""); err == nil && pane != "" {
					src.pane = pane
				}
			}
		}
		if src.pane == "" {
			return nil, errors.New("not inside tmux: name the pane to move, as HOST:PANE")
		}
	case !strings.Contains(target, ":"):
		var err error
		if _, src.pane, err = parseTarget(target, true); err != nil {
			return nil, err
		}
	default:
		var err error
		if host, src.pane, err = parseTarget(target, false); err != nil {
			return nil, err
		}
	}

	// If a local pane is a telepane viewer, teleport the remote pane it shows.
	if host == "" && f.addr == "" {
		if vt := resolveViewerTarget(ctx, src.pane); vt != "" {
			if vHost, vPane, err := parseTarget(vt, false); err == nil {
				src.viewerPane = src.pane
				src.pane = vPane
				if _, _, splitErr := net.SplitHostPort(vHost); splitErr == nil {
					src.addr = vHost
					src.label = vt
				} else {
					host = vHost
					src.label = strings.ToLower(vHost) + ":" + vPane
				}
			}
		}
	}

	// A target without a host is a pane of this machine, and --addr then
	// says where this machine's daemon listens. A named host is this machine
	// when it has its name, or its daemon's address: the OS host name and the
	// tailnet name can differ.
	switch {
	case src.addr != "":
		if here, err := thisDaemonAddr(ctx); err == nil && here == src.addr {
			src.local = true
		}
	default:
		src.local = host == "" || strings.EqualFold(host, shortLocalHostname())
		switch {
		case f.addr != "":
			src.addr = f.addr
		case host == "":
			var err error
			if src.addr, err = thisDaemonAddr(ctx); err != nil {
				return nil, err
			}
		default:
			var err error
			if src.addr, err = daemonAddr("", host); err != nil {
				return nil, err
			}
			if here, err := thisDaemonAddr(ctx); err == nil && here == src.addr {
				src.local = true
			}
		}
	}
	if src.local {
		src.host = shortLocalHostname()
	} else {
		src.host = host
	}
	if src.label == "" {
		if host != "" {
			src.label = strings.ToLower(host) + ":" + src.pane
		} else {
			src.label = src.pane
		}
	}
	src.self = src.local && src.viewerPane == "" && src.pane == os.Getenv("TMUX_PANE")
	return src, nil
}

// resolveViewerTarget returns the remote target (HOST:%N or ADDR:%N) shown by
// local tmux pane, or "" when pane is not a viewer. It checks the pane-level
// @telepane_target first and falls back to the window option only when the
// window holds a single pane, so a local split next to a viewer is never
// mistaken for one.
func resolveViewerTarget(ctx context.Context, pane string) string {
	local, ok, err := localTmuxFromEnv()
	if err != nil || !ok {
		return ""
	}
	if out, err := local.target.Run(ctx, "show-options", "-p", "-v", "-t", pane, targetOption); err == nil {
		if v := strings.TrimSpace(out); v != "" {
			return v
		}
	}
	out, err := local.target.Run(ctx, "display-message", "-p", "-t", pane, "#{window_panes}\t#{"+targetOption+"}")
	if err != nil {
		return ""
	}
	n, v, ok := strings.Cut(out, "\t")
	if ok && n == "1" {
		return strings.TrimSpace(v)
	}
	return ""
}

// thisDaemonAddr is the address of this machine's own daemon.
func thisDaemonAddr(ctx context.Context) (string, error) {
	cfg, err := loadConfig()
	if err != nil {
		return "", err
	}
	return localDaemonAddr(ctx, cfg)
}

func runTeleport(cmd *cobra.Command, target string, f teleportFlags) error {
	ctx := cmd.Context()
	switch {
	case f.popup && f.toAddr != "":
		return errors.New("--popup cannot be used with --to-addr")
	case f.pick && f.toAddr != "":
		return errors.New("--pick cannot be used with --to-addr")
	case f.keep && f.closeSource:
		return errors.New("--keep and --close exclude each other")
	case f.dir != "" && !filepath.IsAbs(f.dir):
		return fmt.Errorf("--dir %q must be an absolute path on the target", f.dir)
	}
	if f.popup {
		return runTeleportPopup(ctx, target, f)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if !f.pick && f.to == "" && f.toAddr == "" {
		if cfg.Teleport.DefaultHost != "" {
			f.to = cfg.Teleport.DefaultHost
		} else {
			return errors.New("--to is required (or set teleport.default_host in the config, or use --pick / --popup)")
		}
	}
	src, err := resolveTeleportSource(ctx, target, f)
	if err != nil {
		return err
	}
	say := func(format string, a ...any) { fmt.Fprintf(cmd.ErrOrStderr(), "telepane: "+format+"\n", a...) }
	if f.pick {
		preferred := f.to
		if preferred == "" {
			preferred = cfg.Teleport.DefaultHost
		}
		cached, _ := (&fleet.Cache{Dir: config.RuntimeDir()}).ReadHosts()
		choices := teleportHostChoices(src.host, src.addr, shortLocalHostname(), preferred, cached)
		if len(choices) == 0 {
			return errors.New("no other hosts available (is the daemon running? see 'telepane hosts')")
		}
		chosen, ok, err := pickTeleportHost(cmd.InOrStdin(), cmd.ErrOrStderr(), src.label, choices)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		f.to = chosen
		say("moving %s to %s...", src.label, f.to)
	}
	toLocal := f.toAddr == "" && strings.EqualFold(f.to, shortLocalHostname())
	var toAddr string
	if toLocal {
		if here, err := thisDaemonAddr(ctx); err == nil {
			toAddr = here
		}
	}
	if toAddr == "" {
		if toAddr, err = daemonAddr(f.toAddr, f.to); err != nil {
			return err
		}
	}
	if toAddr == src.addr {
		return errors.New("the pane is already on that machine")
	}
	toName := strings.ToLower(f.to)
	if toName == "" {
		toName = toAddr
	}

	from, err := rpcclient.Dial(ctx, rpcOptions(src.addr))
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := rpcclient.Dial(ctx, rpcOptions(toAddr))
	if err != nil {
		return err
	}
	defer to.Close()
	// Two names can lead to one daemon, which the addresses as given do not
	// show. Both ends of a teleport share the id, so they must not share
	// the daemon that keeps files under it.
	if from.RemoteAddr() == to.RemoteAddr() {
		return errors.New("the pane is already on that machine")
	}
	if !toLocal {
		if here, err := thisDaemonAddr(ctx); err == nil && here == toAddr {
			toLocal = true
		}
	}

	// Nothing changes anywhere until both sides have said they can do it.
	ip := wire.TeleportInspectParams{Pane: src.pane, Force: f.force, NoHistory: f.noHistory}
	if src.self {
		ip.IgnorePID = os.Getpid()
	}
	var ins wire.TeleportInspectResult
	if err := from.Call(wire.MethodTeleportInspect, ip, &ins, 0); err != nil {
		return teleportErr(err, "the machine that has the pane")
	}
	var prep wire.TeleportPrepareResult
	var until time.Time
	for {
		prep = wire.TeleportPrepareResult{}
		if err := to.Call(wire.MethodTeleportPrepare, wire.TeleportPrepareParams{Inspect: ins, Dir: f.dir}, &prep, wire.TeleportTimeout); err != nil {
			return teleportErr(err, toName)
		}
		if !prep.CodexOpen {
			break
		}
		if until.IsZero() {
			say("waiting for Codex on %s to release this conversation (about a minute after disconnect). Close any other copy there", toName)
			until = time.Now().Add(75 * time.Second)
		}
		if time.Now().After(until) {
			return fmt.Errorf("Codex still has this conversation open on %s. The original pane was left running", toName)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	ip.Have = prep.Have
	var exp wire.TeleportExportResult
	if err := from.Call(wire.MethodTeleportExport, ip, &exp, wire.TeleportTimeout); err != nil {
		return err
	}
	// From here on both daemons hold files for this teleport.
	drop := func(c *rpcclient.Conn) {
		_ = c.Call(wire.MethodTeleportFinish, wire.TeleportFinishParams{ID: exp.ID}, nil, 0)
	}
	if ins.Codex != nil && (exp.Inspect.Codex == nil || ins.Codex.Session != exp.Inspect.Codex.Session || ins.Dir != exp.Inspect.Dir) {
		drop(from)
		return errors.New("the Codex pane changed while the target was getting ready. The original pane was left running")
	}
	for _, b := range exp.Blobs {
		if b.Size > 1<<20 {
			say("sending the %s (%s)", b.Name, formatBytes(b.Size))
		}
		if err := copyTeleportBlob(from, to, exp.ID, b); err != nil {
			drop(from)
			drop(to)
			return err
		}
	}
	var win wire.TeleportImportResult
	err = to.Call(wire.MethodTeleportImport, wire.TeleportImportParams{
		Export: exp, Dir: f.dir, Session: f.session, Force: f.replaceSession,
	}, &win, wire.TeleportTimeout)
	var refused *rpcclient.RemoteError
	switch {
	case errors.As(err, &refused):
		drop(from)
		drop(to)
		return fmt.Errorf("%w (the pane was not moved and still runs where it was)", err)
	case err != nil:
		// The daemon may be going on with it: its files are left alone.
		drop(from)
		return fmt.Errorf("%w: %s may or may not have recreated the pane, so look there before trying again (the pane was not touched and still runs where it was)", err, toName)
	}

	newTarget := win.Pane
	if f.to != "" {
		newTarget = toName + ":" + win.Pane
	}
	fmt.Fprintln(cmd.OutOrStdout(), newTarget)
	if win.Backup != "" {
		say("the conversation that was on %s is kept there as %s", toName, win.Backup)
	}
	if !win.Started {
		drop(from)
		if win.StartError != "" {
			return fmt.Errorf("%s in %s on %s. The original pane was left running", win.StartError, newTarget, toName)
		}
		return fmt.Errorf("could not confirm the agent started in %s on %s within 10 s. Check that pane for prompts or errors. To resume there, run %s. The original pane was left running", newTarget, toName, win.Resume)
	}

	fin := wire.TeleportFinishParams{ID: exp.ID, IgnorePID: ip.IgnorePID, Force: f.force}
	viewer := false
	switch {
	case f.keep:
	case src.local && !f.closeSource:
		// The pane turns into a viewer of its successor. When this command
		// runs in that pane, the request is the last thing it does.
		fin.Pane, fin.Viewer, fin.ViewerAddr, viewer = src.pane, newTarget, f.toAddr, true
	default:
		fin.Pane = src.pane
	}
	// Capture the local session before teleportFinish kills a remote pane
	// (which closes its local viewer window and invalidates src.viewerPane).
	var localTmux *localTmux
	if l, ok, err := localTmuxFromEnv(); err == nil && ok {
		localTmux = l
		if src.viewerPane != "" {
			if sess, err := l.target.Run(ctx, "display-message", "-p", "-t", src.viewerPane, "#{session_id}"); err == nil && strings.HasPrefix(sess, "$") {
				l.session = sess
			}
		} else if sess := l.resolveSession(ctx); sess != "" {
			l.session = sess
		}
	}
	// Killing the pane this command runs in kills the command: what is to
	// happen after that has to happen before.
	opened := false
	if src.self && fin.Pane != "" && !viewer && !f.noOpen && !toLocal {
		if localTmux != nil {
			_, _ = openWindow(ctx, localTmux, newTarget, f.toAddr, "", true, false, -1)
			opened = true
		}
	}
	if err := from.Call(wire.MethodTeleportFinish, fin, nil, 0); err != nil {
		if fin.Pane == "" {
			return err
		}
		drop(from)
		return fmt.Errorf("the pane was recreated on %s as %s, and the old one was not closed: %w", toName, newTarget, err)
	}
	if toLocal && !f.noOpen && win.Window != "" && localTmux != nil {
		_ = localTmux.focus(ctx, localTmux.session, win.Window)
		return nil
	}
	if viewer || opened || f.noOpen || toLocal || f.keep && src.local {
		return nil
	}
	if localTmux == nil {
		return nil
	}
	_, err = openWindow(ctx, localTmux, newTarget, f.toAddr, "", true, false, -1)
	return err
}

// copyTeleportBlob moves one file of an export from the source daemon to the
// target daemon, a chunk at a time.
func copyTeleportBlob(from, to *rpcclient.Conn, id string, b wire.TeleportBlob) error {
	var off int64
	for {
		var chunk wire.TeleportReadResult
		if err := from.Call(wire.MethodTeleportRead, wire.TeleportReadParams{ID: id, Name: b.Name, Offset: off}, &chunk, 0); err != nil {
			return fmt.Errorf("reading the %s: %w", b.Name, err)
		}
		// A first chunk is sent even when empty: it creates the file.
		if len(chunk.Data) > 0 || off == 0 {
			var res wire.TeleportWriteResult
			err := to.Call(wire.MethodTeleportWrite, wire.TeleportWriteParams{ID: id, Name: b.Name, Offset: off, Data: chunk.Data}, &res, 0)
			if err != nil {
				return fmt.Errorf("sending the %s: %w", b.Name, err)
			}
			off += int64(len(chunk.Data))
		}
		if chunk.EOF || len(chunk.Data) == 0 {
			break
		}
	}
	if off != b.Size {
		return fmt.Errorf("the %s changed while it was read: got %d of %d bytes", b.Name, off, b.Size)
	}
	return nil
}

// teleportErr explains the error of a daemon that is too old to teleport.
func teleportErr(err error, who string) error {
	if rpcclient.IsUnknownMethod(err) {
		return fmt.Errorf("telepane on %s is too old to teleport: run 'telepane update'", who)
	}
	return err
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d kB", n/1000)
}
