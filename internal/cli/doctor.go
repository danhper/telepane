package cli

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/doctor"
	"github.com/danhper/telepane/internal/service"
)

func init() { register(newDoctorCmd) }

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check that telepane can work on this machine",
		Long: `Run read-only health checks (config, tmux, runtime directory, background
service) and print one line per check with a hint for fixing problems. Exits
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
			)
			if m, err := service.New(); err == nil {
				checks = append(checks, doctor.Service(m))
			}
			if doctor.Print(cmd.OutOrStdout(), doctor.Run(cmd.Context(), checks)) {
				return errors.New("some checks failed")
			}
			return nil
		},
	}
}
