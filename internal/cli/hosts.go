package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
)

func init() { register(newHostsCmd) }

type hostsEntry struct {
	Host      string `json:"host"`
	Addr      string `json:"addr"`
	Connected bool   `json:"connected"`
	Error     string `json:"error,omitempty"`
	LastSeen  int64  `json:"last_seen"`
	// ActiveAt is when the user last used the host, 0 when nobody is attached.
	ActiveAt    int64  `json:"active_at"`
	Version     string `json:"version"`
	OS          string `json:"os,omitempty"`
	Arch        string `json:"arch,omitempty"`
	TmuxVersion string `json:"tmux_version"`
	Panes       int    `json:"panes"`
}

func newHostsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "hosts",
		Short: "List the other machines this daemon syncs with",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cache := &fleet.Cache{Dir: config.RuntimeDir()}
			hosts, err := cache.ReadHosts()
			if err != nil {
				return err
			}
			entries := make([]hostsEntry, 0, len(hosts))
			for _, h := range hosts {
				entries = append(entries, hostsEntry{
					Host: h.Host, Addr: h.Addr, Connected: h.Connected, Error: h.Error,
					LastSeen: h.LastSeen, ActiveAt: h.ActiveAt, Version: h.Version, OS: h.OS, Arch: h.Arch, TmuxVersion: h.TmuxVersion, Panes: len(h.Panes),
				})
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{"hosts": entries})
			}
			printHosts(out, entries)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func printHosts(w io.Writer, entries []hostsEntry) {
	if len(entries) == 0 {
		fmt.Fprintln(w, "no hosts known; is the daemon running? (telepane service install)")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "HOST\tADDRESS\tSTATE\tLAST SEEN\tACTIVE\tTELEPANE\tPLATFORM\tTMUX\tPANES")
	for _, e := range entries {
		state := "connected"
		if !e.Connected {
			state = "offline"
			if e.Error != "" {
				state += " (" + clean(e.Error) + ")"
				if isDialTimeout(e.Error) {
					state += " (run telepane doctor)"
				}
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n", clean(e.Host), clean(e.Addr), state,
			ago(e.LastSeen), activeAgo(e.ActiveAt), clean(e.Version), platform(e), clean(e.TmuxVersion), e.Panes)
	}
	_ = tw.Flush()
}

// isDialTimeout reports whether a host's error is a connection that got no
// answer, which usually means the tailnet policy blocks the port. The error is
// stored as text, so this looks for what net's timeout errors say.
func isDialTimeout(msg string) bool {
	return strings.Contains(msg, "dial ") &&
		(strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "deadline exceeded"))
}

// platform is "os/arch", or "-" for a daemon too old to report it.
func platform(e hostsEntry) string {
	if e.OS == "" {
		return "-"
	}
	return clean(e.OS) + "/" + clean(e.Arch)
}

// activeAgo says when the user last used a host; "-" when nobody is attached.
func activeAgo(t int64) string {
	if t <= 0 {
		return "-"
	}
	return ago(t)
}
