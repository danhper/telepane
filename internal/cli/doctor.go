package cli

import (
	"errors"
	"net"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/doctor"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/notify"
	"github.com/danhper/telepane/internal/service"
	"github.com/danhper/telepane/internal/tailnet"
)

func init() { register(newDoctorCmd) }

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check that telepane can work on this machine",
		Long: `Run read-only health checks (config, tmux, runtime directory, background
service, reachability of your other machines) and print one line per check with a hint for fixing problems. Exits
non-zero if any check failed; warnings do not fail it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			checks := []doctor.Check{doctor.ConfigFile(configPath)}
			// A broken config is reported by the first check; the rest fall
			// back to defaults so that one problem does not hide the others.
			cfg, err := loadConfig()
			if err != nil {
				cfg = config.Default()
			}
			target := cfg.Target()
			checks = append(checks,
				doctor.TmuxVersion(target),
				doctor.TmuxServer(target),
				doctor.RuntimeDir(config.RuntimeDir()),
				doctor.Notifier(notify.NewSystemSender(cfg.Notify.Command)),
			)
			if m, err := service.New(); err == nil {
				checks = append(checks, doctor.Service(m))
			}
			bin := tailnet.FindBinary()
			var network tailnet.Network
			if bin != "" {
				network = tailnet.NewCLI(bin)
			}
			checks = append(checks, doctor.Tailscale(bin, network))
			if network != nil {
				addr := ""
				if cfg.Listen.Addr != "" {
					addr = net.JoinHostPort(cfg.Listen.Addr, strconv.Itoa(cfg.Listen.Port))
				}
				checks = append(checks, doctor.Daemon(network, addr, cfg.Listen.Port, nil))
			}
			checks = append(checks, doctor.VersionSkew(Version, (&fleet.Cache{Dir: config.RuntimeDir()}).ReadHosts))
			results := doctor.Run(cmd.Context(), checks)
			if network != nil {
				results = append(results, doctor.Peers(doctor.PeersOptions{
					Network: network, AllowTags: cfg.Peers.AllowTags, Port: cfg.Listen.Port,
				})(cmd.Context())...)
			}
			if doctor.Print(cmd.OutOrStdout(), results) {
				return errors.New("some checks failed")
			}
			return nil
		},
	}
}
