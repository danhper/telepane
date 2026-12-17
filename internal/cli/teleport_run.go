package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/teleport/history"
)

func init() { register(newTeleportRunCmd) }

// newTeleportRunCmd is the first process of a pane that teleport created. tmux
// has no way to load rows into a pane's history, so this process writes the
// scrollback that came with the pane to its terminal, where it scrolls into
// the history, and then turns into the program.
func newTeleportRunCmd() *cobra.Command {
	var historyFile string
	cmd := &cobra.Command{
		Use:    "teleport-run [--history FILE] [-- COMMAND ARGS...]",
		Short:  "Replay a teleported pane's scrollback, then become its program",
		Hidden: true,
		Args:   cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if historyFile != "" {
				replayHistory(historyFile)
			}
			env := os.Environ()
			if len(args) > 0 {
				path, err := findProgram(args[0])
				if err == nil {
					err = syscall.Exec(path, args, env)
				}
				// The pane must not close on the user: say what to run
				// and leave them a shell to run it in.
				fmt.Fprintf(os.Stderr, "telepane: cannot start %s: %v\n", args[0], err)
				fmt.Fprintf(os.Stderr, "telepane: to continue by hand, run: %s\n", strings.Join(args, " "))
			}
			shell := os.Getenv("SHELL")
			if shell == "" {
				shell = "/bin/sh"
			}
			// A leading dash makes it a login shell, as tmux starts them.
			if err := syscall.Exec(shell, []string{"-" + filepath.Base(shell)}, env); err != nil {
				return fmt.Errorf("cannot start %s: %w", shell, err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&historyFile, "history", "", "file with the scrollback to replay; it is removed")
	return cmd
}

// replayHistory writes the scrollback and removes its file and the directory
// the daemon made for it. A failure costs the scrollback, not the pane.
func replayHistory(path string) {
	data, err := os.ReadFile(path)
	_ = os.Remove(path)
	_ = os.Remove(filepath.Dir(path))
	if err != nil {
		fmt.Fprintf(os.Stderr, "telepane: the scrollback did not come along: %v\n", err)
		return
	}
	_ = history.Replay(os.Stdout, data)
}

// findProgram looks for name in PATH and then where agents install
// themselves: a pane started by the daemon does not have the PATH that the
// user's shell startup files build.
func findProgram(name string) (string, error) {
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	if filepath.Base(name) != name {
		return "", errors.New("not found")
	}
	dirs := []string{"/opt/homebrew/bin", "/usr/local/bin"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append([]string{
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".claude", "local"),
			filepath.Join(home, "bin"),
		}, dirs...)
	}
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", errors.New("not found in PATH")
}
