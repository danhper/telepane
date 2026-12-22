// Command daemon is the telepane used for recording the demo: the regular
// command line, plus "demo-daemon". The two are one binary because a daemon
// starts viewers by running its own executable.
//
// demo-daemon is the regular server with one difference: the other machine is reached
// through an SSH forward on loopback instead of over the tailnet, so the demo
// can run next to the real daemons, which own the port the tailnet allows.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/danhper/telepane/internal/cli"
	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/server"
	"github.com/danhper/telepane/internal/tailnet"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "demo-daemon" {
		os.Exit(cli.Execute())
	}
	flag := flag.NewFlagSet("demo-daemon", flag.ExitOnError)
	listen := flag.String("listen", "127.0.0.1:29850", "loopback address to listen on")
	peer := flag.String("peer", "", "name of the other machine")
	peerPort := flag.Int("peer-port", 29851, "loopback port forwarded to the other machine's daemon")
	_ = flag.Parse(os.Args[2:])
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(*listen, *peer, *peerPort, log); err != nil {
		log.Error("demo daemon", "err", err)
		os.Exit(1)
	}
}

func run(listen, peer string, peerPort int, log *slog.Logger) error {
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	// A bare default target would be the developer's real tmux server.
	if cfg.Tmux.SocketName == "" || !strings.HasPrefix(cfg.Tmux.SocketName, "tp-") {
		log.Error("the config must name a tp-* tmux socket")
		os.Exit(2)
	}
	if ap, err := netip.ParseAddrPort(listen); err != nil || !ap.Addr().IsLoopback() {
		log.Error("listen must be a loopback address", "listen", listen)
		os.Exit(2)
	}
	cfg.Listen.Port = peerPort
	loopback := netip.MustParseAddr("127.0.0.1")
	self := tailnet.Peer{Name: server.ShortHostname(), Addrs: []netip.Addr{loopback}, UserID: 1, Online: true}
	s, err := server.New(server.Options{
		Config:     cfg,
		Target:     cfg.Target(),
		ListenAddr: listen,
		Network: &tailnet.Static{
			SelfPeer:   self,
			PeerList:   []tailnet.Peer{{Name: peer, Addrs: []netip.Addr{loopback}, UserID: 1, Online: true}},
			Identities: map[netip.Addr]tailnet.Identity{loopback: {Node: peer, UserID: 1}},
		},
		Version:    "demo",
		RuntimeDir: config.RuntimeDir(),
		Logger:     log,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return s.Run(ctx)
}
