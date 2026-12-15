// Package fleet shares what each machine's tmux is running. A Publisher turns
// the local tmux server into an inventory of panes plus mirrored state files
// and serves them to subscribers; a Subscriber (one per peer) writes what it
// receives to a Cache directory that other tools read.
package fleet

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/wire"
)

// ErrNoServer is returned by ListPanes when no tmux server is running.
var ErrNoServer = errors.New("fleet: no tmux server running")

// sep separates fields in the list-panes format. A control character cannot
// appear in names, titles or paths that tmux prints, unlike a space or tab.
const sep = "\x1f"

var paneFields = []string{
	"pane_id", "session_name", "session_id", "window_name", "window_id",
	"window_index", "pane_index", "pane_pid", "pane_current_command",
	"pane_current_path", "pane_title", "pane_width", "pane_height",
	"pane_active", "window_active", "session_attached", "alternate_on",
	"pane_dead", "window_activity",
}

// ListPanes returns every pane of the tmux server with one tmux call. options
// are tmux user option names such as "@pane_role"; their per-pane values end
// up in Pane.Options when set. A window linked into several sessions is listed
// once per session by tmux; here each pane appears once, preferring an attached
// session. When no server runs the result is (nil, ErrNoServer).
func ListPanes(ctx context.Context, t tmuxctl.Target, options []string) ([]wire.Pane, error) {
	var format strings.Builder
	for i, f := range paneFields {
		if i > 0 {
			format.WriteString(sep)
		}
		format.WriteString("#{" + f + "}")
	}
	for _, o := range options {
		format.WriteString(sep + "#{" + o + "}")
	}
	out, err := t.Run(ctx, "list-panes", "-a", "-F", format.String())
	if err != nil {
		if isNoServer(err) {
			return nil, ErrNoServer
		}
		return nil, err
	}
	return parsePanes(out, options), nil
}

func isNoServer(err error) bool {
	msg := err.Error()
	for _, s := range []string{"no server running", "error connecting to", "failed to connect to server"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func parsePanes(out string, options []string) []wire.Pane {
	var panes []wire.Pane
	index := map[string]int{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, sep)
		if len(f) != len(paneFields)+len(options) {
			continue
		}
		p := wire.Pane{
			ID:              f[0],
			Session:         f[1],
			SessionID:       f[2],
			Window:          f[3],
			WindowID:        f[4],
			WindowIndex:     atoi(f[5]),
			Index:           atoi(f[6]),
			PID:             atoi(f[7]),
			Command:         f[8],
			Path:            f[9],
			Title:           f[10],
			Cols:            atoi(f[11]),
			Rows:            atoi(f[12]),
			Active:          f[13] == "1",
			WindowActive:    f[14] == "1",
			SessionAttached: atoi(f[15]),
			Alt:             f[16] == "1",
			Dead:            f[17] == "1",
			Activity:        int64(atoi(f[18])),
		}
		for i, o := range options {
			if v := f[len(paneFields)+i]; v != "" {
				if p.Options == nil {
					p.Options = map[string]string{}
				}
				p.Options[o] = v
			}
		}
		if i, seen := index[p.ID]; seen {
			// Keep the first listing unless this one is from an attached
			// session and the kept one is not.
			if panes[i].SessionAttached == 0 && p.SessionAttached > 0 {
				panes[i] = p
			}
			continue
		}
		index[p.ID] = len(panes)
		panes = append(panes, p)
	}
	return panes
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}
