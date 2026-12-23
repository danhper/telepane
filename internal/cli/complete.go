package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/server"
)

// completeTargets offers cached HOST:%PANE refs with session/command/title
// descriptions for commands that take a TARGET argument.
func completeTargets(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	hosts, err := (&fleet.Cache{Dir: config.RuntimeDir()}).ReadHosts()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	prefix := strings.ToLower(toComplete)
	var out []string
	for _, h := range hosts {
		for _, p := range h.Panes {
			ref := h.Host + ":" + p.ID
			if prefix != "" && !strings.HasPrefix(strings.ToLower(ref), prefix) {
				continue
			}
			desc := fmt.Sprintf("%s:%s %s", clean(p.Session), clean(p.Window), clean(p.Command))
			if t := strings.TrimSpace(clean(p.Title)); t != "" {
				desc += " — " + t
			}
			out = append(out, ref+"\t"+desc)
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// completeHosts offers known host names from the fleet cache (plus this host
// when includeLocal is true) for --host flags.
func completeHosts(includeLocal bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		prefix := strings.ToLower(toComplete)
		seen := map[string]bool{}
		var out []string
		add := func(name, desc string) {
			k := strings.ToLower(name)
			if name == "" || seen[k] {
				return
			}
			if prefix != "" && !strings.HasPrefix(k, prefix) {
				return
			}
			seen[k] = true
			if desc != "" {
				out = append(out, name+"\t"+desc)
			} else {
				out = append(out, name)
			}
		}
		if includeLocal {
			add(server.ShortHostname(), "local")
		}
		hosts, _ := (&fleet.Cache{Dir: config.RuntimeDir()}).ReadHosts()
		for _, h := range hosts {
			state := "offline"
			if h.Connected {
				state = fmt.Sprintf("%d panes", len(h.Panes))
			}
			add(h.Host, state)
		}
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}
