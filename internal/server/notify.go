package server

import (
	"context"

	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/notify"
	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/wire"
)

// newNotifier wires the notification router to this daemon's tmux server,
// fleet cache and publisher. Peers are called with the address the fleet
// subscriber dials, which came from Tailscale or the config.
func (s *Server) newNotifier() *notify.Router {
	sender := s.o.Sender
	if sender == nil {
		sender = notify.NewSystemSender(s.o.Config.Notify.Command)
	}
	return notify.NewRouter(notify.Options{
		Self:     s.host,
		Config:   s.o.Config.Notify,
		Sender:   sender,
		ActiveAt: func() int64 { return s.pub.Inventory().ActiveAt },
		Peers: func() []notify.Peer {
			hosts, err := s.cache.ReadHosts()
			if err != nil {
				return nil
			}
			peers := make([]notify.Peer, 0, len(hosts))
			for _, h := range hosts {
				peers = append(peers, notify.Peer{Host: h.Host, Addr: h.Addr, Online: h.Connected, ActiveAt: h.ActiveAt})
			}
			return peers
		},
		Clients: func(ctx context.Context) ([]fleet.Client, error) {
			return fleet.ListClients(ctx, s.o.Target)
		},
		Forward: func(ctx context.Context, addr string, p wire.NotifyParams) (*wire.NotifyResult, error) {
			return rpcclient.Notify(ctx, rpcclient.Options{Addr: addr, Host: s.host, Version: s.o.Version}, p)
		},
		Log: s.log,
	})
}
