package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/danhper/telepane/internal/fleet"
)

// teleportHostChoices builds the ordered list of destination hosts for a
// teleport from srcHost/srcAddr. The source host itself is excluded. When
// preferred is set and differs from the source host, it is placed first and
// marked as the default; otherwise, for a remote source pane, localHost is
// placed first so that pressing Enter brings the pane back to this machine.
func teleportHostChoices(srcHost, srcAddr, localHost, preferred string, cached []fleet.HostFile) []hostChoice {
	return buildHostChoices(srcHost, srcAddr, localHost, preferred, cached)
}

// pickTeleportHost puts stdin in raw mode and lets the user select a
// destination host for teleporting label.
func pickTeleportHost(in io.Reader, out io.Writer, label string, choices []hostChoice) (host string, ok bool, err error) {
	return pickHost(in, out, hostPickerPrompt{
		Header: fmt.Sprintf("Teleport %s to:", label),
		Action: "teleport",
	}, choices)
}

// runTeleportPopup opens a tmux popup on the invoking client running
// `telepane teleport --pick` for target.
func runTeleportPopup(ctx context.Context, target string, f teleportFlags) error {
	local, ok, err := localTmuxFromEnv()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("--popup requires tmux")
	}

	// Find the invoking client and, when target is omitted, its active pane.
	client, activePane, err := findPopupClient(ctx, local, target)
	if err != nil {
		return err
	}
	if client == "" {
		return errors.New("no attached tmux client for --popup")
	}
	if target == "" {
		if target = os.Getenv("TMUX_PANE"); target == "" {
			target = activePane
		}
	}
	if target == "" {
		return errors.New("cannot determine which pane to teleport: pass TARGET or #{pane_id}")
	}

	exe, err := telepaneExecutable()
	if err != nil {
		return err
	}
	argv := buildPopupCommand(exe, configPath, target, f)
	return launchTmuxPopup(ctx, local, client, " Teleport ", argv)
}

func buildPopupCommand(exe, cfgPath, target string, f teleportFlags) []string {
	argv := []string{exe}
	if cfgPath != "" {
		argv = append(argv, "--config", cfgPath)
	}
	argv = append(argv, "teleport", "--pick")
	if f.to != "" {
		argv = append(argv, "--to", f.to)
	}
	if f.addr != "" {
		argv = append(argv, "--addr", f.addr)
	}
	if f.dir != "" {
		argv = append(argv, "--dir", f.dir)
	}
	if f.session != "" {
		argv = append(argv, "--session", f.session)
	}
	if f.keep {
		argv = append(argv, "--keep")
	}
	if f.closeSource {
		argv = append(argv, "--close")
	}
	if f.force {
		argv = append(argv, "--force")
	}
	if f.replaceSession {
		argv = append(argv, "--replace-session")
	}
	if f.noHistory {
		argv = append(argv, "--no-history")
	}
	if f.noOpen {
		argv = append(argv, "--no-open")
	}
	if target != "" {
		argv = append(argv, "--", target)
	}
	return argv
}
