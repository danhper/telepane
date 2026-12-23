package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/server"
	"github.com/danhper/telepane/internal/wire"
)

func init() { register(newLsCmd) }

// lsPane is one pane in the JSON output.
type lsPane struct {
	// Ref is what `telepane attach` takes: HOST:PANE.
	Ref string `json:"ref"`
	fleet.PaneJSON
}

type lsHost struct {
	Host      string `json:"host"`
	Local     bool   `json:"local"`
	Connected bool   `json:"connected"`
	LastSeen  int64  `json:"last_seen"`
	// ActiveAt is when the user last used the host, 0 when nobody is attached.
	ActiveAt int64    `json:"active_at"`
	Error    string   `json:"error,omitempty"`
	Panes    []lsPane `json:"panes"`
}

type lsDoc struct {
	Hosts []lsHost `json:"hosts"`
}

func newLsCmd() *cobra.Command {
	var asJSON, quiet bool
	var only string
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List the tmux panes on this machine and on your other machines",
		Long: `List every pane telepane knows about. Other machines' panes come from the
daemon's cache, so they are as fresh as its last sync; a machine that is
offline is listed with how long ago it was seen. Pass the PANE column to
'telepane attach'.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			doc, err := collectPanes(cmd, cfg, only)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(doc)
			}
			if quiet {
				for _, h := range doc.Hosts {
					for _, p := range h.Panes {
						fmt.Fprintln(cmd.OutOrStdout(), p.Ref)
					}
				}
				return nil
			}
			printPanes(cmd.OutOrStdout(), doc)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "print only HOST:%PANE refs, one per line")
	cmd.Flags().StringVar(&only, "host", "", "only this host")
	_ = cmd.RegisterFlagCompletionFunc("host", completeHosts(true))
	return cmd
}

func collectPanes(cmd *cobra.Command, cfg *config.Config, only string) (*lsDoc, error) {
	doc := &lsDoc{Hosts: []lsHost{}}
	local := server.ShortHostname()
	if only == "" || strings.EqualFold(only, local) {
		panes, err := fleet.ListPanes(cmd.Context(), cfg.Target(), cfg.Inventory.Options)
		if err != nil && !errors.Is(err, fleet.ErrNoServer) {
			return nil, fmt.Errorf("list local panes: %w", err)
		}
		h := lsHost{Host: local, Local: true, Connected: true, LastSeen: now().Unix()}
		h.Panes = toLsPanes(local, wirePanesJSON(panes))
		if clients, err := fleet.ListClients(cmd.Context(), cfg.Target()); err == nil {
			h.ActiveAt = fleet.LatestActivity(clients)
		}
		doc.Hosts = append(doc.Hosts, h)
	}
	cache := &fleet.Cache{Dir: config.RuntimeDir()}
	hosts, err := cache.ReadHosts()
	if err != nil {
		return nil, fmt.Errorf("read host cache: %w", err)
	}
	for _, hf := range hosts {
		if (only != "" && !strings.EqualFold(hf.Host, only)) || strings.EqualFold(hf.Host, local) {
			continue
		}
		doc.Hosts = append(doc.Hosts, lsHost{
			Host: hf.Host, Connected: hf.Connected, LastSeen: hf.LastSeen, ActiveAt: hf.ActiveAt,
			Error: hf.Error, Panes: toLsPanes(hf.Host, hf.Panes),
		})
	}
	if only != "" && len(doc.Hosts) == 0 {
		return nil, fmt.Errorf("unknown host %q (see `telepane hosts`)", only)
	}
	return doc, nil
}

// wirePanesJSON converts like the host cache does; fleet keeps its converter
// private.
func wirePanesJSON(panes []wire.Pane) []fleet.PaneJSON {
	out := make([]fleet.PaneJSON, len(panes))
	for i, p := range panes {
		out[i] = fleet.PaneJSON{
			ID: p.ID, Session: p.Session, SessionID: p.SessionID, Window: p.Window,
			WindowID: p.WindowID, WindowIndex: p.WindowIndex, Index: p.Index, PID: p.PID,
			Command: p.Command, Path: p.Path, Title: p.Title, Cols: p.Cols, Rows: p.Rows,
			Active: p.Active, WindowActive: p.WindowActive, SessionAttached: p.SessionAttached,
			Alt: p.Alt, Dead: p.Dead, Activity: p.Activity, Options: p.Options,
		}
	}
	return out
}

func toLsPanes(host string, panes []fleet.PaneJSON) []lsPane {
	out := make([]lsPane, 0, len(panes))
	for _, p := range panes {
		out = append(out, lsPane{Ref: host + ":" + p.ID, PaneJSON: p})
	}
	return out
}

func printPanes(w io.Writer, doc *lsDoc) {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "HOST\tPANE\tSESSION\tWINDOW\tCOMMAND\tTITLE\tPATH")
	for _, h := range doc.Hosts {
		for _, p := range h.Panes {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", clean(h.Host), clean(p.Ref), clean(p.Session),
				strconv.Itoa(p.WindowIndex)+":"+clean(p.Window), clean(p.Command), clean(p.Title), clean(tildePath(p.Path)))
		}
	}
	_ = tw.Flush()
	for _, h := range doc.Hosts {
		if h.Connected {
			continue
		}
		note := fmt.Sprintf("note: %s is offline, last seen %s", h.Host, ago(h.LastSeen))
		if h.Error != "" {
			note += " (" + clean(h.Error) + ")"
		}
		if len(h.Panes) > 0 {
			note += "; its panes above are from then"
		}
		fmt.Fprintln(w, note)
	}
}
