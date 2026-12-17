package fleet

import (
	"context"
	"strings"

	"github.com/danhper/telepane/internal/tmuxctl"
)

// Client is a regular (non-control) tmux client: a terminal someone is
// sitting at. Control-mode clients, such as the daemon's own, are not
// listed.
type Client struct {
	// Activity is the unix time of the client's last input.
	Activity int64
	// Pane is the pane the client currently shows.
	Pane string
	// Target is the @telepane_target option of the window the client shows,
	// set on windows that run a telepane viewer.
	Target string
}

// ListClients returns the regular clients of the tmux server with one tmux
// call. When no server runs the result is empty and the error nil: nobody is
// attached to a server that is not there.
func ListClients(ctx context.Context, t tmuxctl.Target) ([]Client, error) {
	out, err := t.Run(ctx, "list-clients", "-F",
		"#{client_control_mode}"+sep+"#{client_activity}"+sep+"#{pane_id}"+sep+"#{@telepane_target}")
	if err != nil {
		if isNoServer(err) {
			return nil, nil
		}
		return nil, err
	}
	return parseClients(out), nil
}

func parseClients(out string) []Client {
	var clients []Client
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, sep)
		if len(f) != 4 || f[0] != "0" {
			continue
		}
		clients = append(clients, Client{Activity: int64(atoi(f[1])), Pane: f[2], Target: f[3]})
	}
	return clients
}

// ActivityBucket is the resolution of the activity time that is published.
// Typing changes a client's activity every keystroke; a coarser value keeps
// that from resending the inventory to every peer.
const ActivityBucket = 5

// LatestActivity returns the most recent activity among clients, rounded down
// to ActivityBucket seconds, or 0 when there are none.
func LatestActivity(clients []Client) int64 {
	var latest int64
	for _, c := range clients {
		latest = max(latest, c.Activity)
	}
	return latest / ActivityBucket * ActivityBucket
}
