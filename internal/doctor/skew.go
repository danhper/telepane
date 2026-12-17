package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/danhper/telepane/internal/fleet"
)

// VersionSkew warns about peers that run a different telepane than this
// machine, going by what the daemon last heard from them. Mixed versions
// mostly work, but a new command meets an old daemon's "unknown method".
func VersionSkew(local string, hosts func() ([]fleet.HostFile, error)) Check {
	return func(context.Context) Result {
		const name = "versions"
		list, err := hosts()
		if err != nil {
			return Result{name, Warn, "cannot read the host cache: " + err.Error(), "is the daemon running? (telepane service install)"}
		}
		var differ []string
		known := 0
		for _, h := range list {
			if h.Version == "" {
				continue
			}
			known++
			if h.Version != local {
				differ = append(differ, fmt.Sprintf("%s runs %s", h.Host, h.Version))
			}
		}
		if len(differ) > 0 {
			return Result{name, Warn, fmt.Sprintf("this machine runs %s, but %s", local, strings.Join(differ, ", ")),
				"run `telepane update --hosts all`"}
		}
		if known == 0 {
			return Result{Name: name, Level: OK, Message: "no peer versions known yet"}
		}
		return Result{Name: name, Level: OK, Message: fmt.Sprintf("all %d peer(s) run %s", known, local)}
	}
}
