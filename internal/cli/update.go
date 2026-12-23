package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/install"
	"github.com/danhper/telepane/internal/release"
	"github.com/danhper/telepane/internal/rpcclient"
	"github.com/danhper/telepane/internal/service"
	"github.com/danhper/telepane/internal/wire"
)

func init() { register(newUpdateCmd) }

type updateOptions struct {
	Version   string
	Hosts     string
	FromBuild bool
	DryRun    bool
	Yes       bool
	SkipLocal bool
}

// updateDeps is everything runUpdate needs from the outside world, so that
// tests can run it without a network, a service manager or real binaries.
type updateDeps struct {
	Source release.Source
	// Hosts lists the other machines the daemon knows.
	Hosts func() ([]fleet.HostFile, error)
	// Executable returns the path of the running telepane binary.
	Executable func() (string, error)
	// RestartLocal restarts the local service. It returns false, nil when no
	// service is installed.
	RestartLocal func() (bool, error)
	// Upload sends one chunk of a binary to the daemon at addr (used by tests).
	Upload func(ctx context.Context, addr string, p wire.InstallBinaryParams) (*wire.InstallBinaryResult, error)
	// UploadAll streams a full binary over one RPC connection. When nil,
	// updateRemote falls back to chunked calls via Upload.
	UploadAll func(ctx context.Context, addr string, bin []byte, version string, onChunk func(sent, total int)) (*wire.InstallBinaryResult, error)

	LocalHost string
	Current   string
	Platform  release.Platform
	// Always updates even when the version is the same: for builds.
	Always bool
	In     io.Reader
	Out    io.Writer
}

func newUpdateCmd() *cobra.Command {
	var o updateOptions
	cmd := &cobra.Command{
		Use:   "update [--version vX.Y.Z] [--hosts all|HOST,...] [--skip-local] [--from-build] [--dry-run] [--yes]",
		Short: "Install a new telepane on this machine and optionally the others",
		Long: `Install a telepane release on this machine, and with --hosts on your other
machines too, then restart their daemons.

Releases come from GitHub: through the gh CLI when it is installed and
logged in, else directly from the GitHub API (using $GITHUB_TOKEN or
$GH_TOKEN if set). The download is checked against the release's
checksums.txt.
--from-build builds the current source tree instead (run it in a checkout),
which replaces copying binaries around by hand.

This machine's binary is replaced in place, the previous one kept as
<binary>.old, and the service is restarted when it is installed. Other
machines receive the binary through their daemon (the install-binary request),
which checks it is for its own platform, replaces its own binary and exits so
that systemd or launchd start the new one. A machine whose daemon predates this
request is reported and has to be updated once by hand. The plan is shown
first and needs confirmation unless --yes is given.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := newUpdateDeps(cmd, o)
			if err != nil {
				return err
			}
			return runUpdate(cmd.Context(), d, o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.Version, "version", "", "release to install, such as v0.3.0 (default: the latest)")
	f.StringVar(&o.Hosts, "hosts", "", "also update these machines: all, or a comma-separated list")
	f.BoolVar(&o.FromBuild, "from-build", false, "build the current source tree instead of downloading a release")
	f.BoolVar(&o.DryRun, "dry-run", false, "show the plan and stop")
	f.BoolVar(&o.Yes, "yes", false, "do not ask for confirmation")
	f.BoolVar(&o.SkipLocal, "skip-local", false, "do not update this machine, only --hosts")
	return cmd
}

func newUpdateDeps(cmd *cobra.Command, o updateOptions) (*updateDeps, error) {
	if o.FromBuild && o.Version != "" {
		return nil, errors.New("--from-build and --version cannot be used together")
	}
	var src release.Source
	if o.FromBuild {
		src = &release.Build{Dir: "."}
	} else {
		token := os.Getenv("GITHUB_TOKEN")
		if token == "" {
			token = os.Getenv("GH_TOKEN")
		}
		src = &release.GitHub{Version: o.Version, Token: token}
	}
	return &updateDeps{
		Source: src,
		Hosts:  func() ([]fleet.HostFile, error) { return (&fleet.Cache{Dir: config.RuntimeDir()}).ReadHosts() },
		Executable: func() (string, error) {
			exe, err := os.Executable()
			if err != nil {
				return "", err
			}
			return install.Resolve(exe)
		},
		RestartLocal: func() (bool, error) {
			m, err := service.New()
			if err != nil {
				return false, nil
			}
			st, err := m.Status()
			if err != nil || !st.Installed {
				return false, nil
			}
			return true, m.Restart()
		},
		Upload: func(ctx context.Context, addr string, p wire.InstallBinaryParams) (*wire.InstallBinaryResult, error) {
			return rpcclient.InstallBinary(ctx, rpcOptions(addr), p)
		},
		UploadAll: func(ctx context.Context, addr string, bin []byte, version string, onChunk func(sent, total int)) (*wire.InstallBinaryResult, error) {
			return rpcclient.InstallBinaryStream(ctx, rpcOptions(addr), bin, version, onChunk)
		},
		LocalHost: strings.ToLower(shortLocalHostname()),
		Current:   Version,
		Platform:  release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
		Always:    o.FromBuild,
		In:        cmd.InOrStdin(),
		Out:       cmd.OutOrStdout(),
	}, nil
}

// updateTarget is one machine in the plan.
type updateTarget struct {
	Host     string
	Addr     string
	Local    bool
	Platform release.Platform
	Current  string
	// Skip is why the machine is left alone; empty when it is updated.
	Skip string
}

func (t updateTarget) active() bool { return t.Skip == "" }

func runUpdate(ctx context.Context, d *updateDeps, o updateOptions) error {
	if o.SkipLocal && o.Hosts == "" {
		return errors.New("--skip-local needs --hosts")
	}
	version, err := d.Source.Resolve(ctx)
	if err != nil {
		return err
	}
	targets, err := planTargets(d, o, version)
	if err != nil {
		return err
	}
	printPlan(d.Out, targets, version)

	var platforms []release.Platform
	seen := map[release.Platform]bool{}
	for _, t := range targets {
		if t.active() && !seen[t.Platform] {
			seen[t.Platform] = true
			platforms = append(platforms, t.Platform)
		}
	}
	if len(platforms) == 0 {
		fmt.Fprintln(d.Out, "nothing to update")
		return nil
	}
	if o.DryRun {
		return nil
	}
	if !o.Yes {
		ok, err := confirm(d.In, d.Out)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("cancelled")
		}
	}

	fmt.Fprintf(d.Out, "fetching %s for %s\n", version, platformList(platforms))
	bins, err := d.Source.Fetch(ctx, version, platforms)
	if err != nil {
		return err
	}

	failed := 0
	// Other machines first: a problem with the binary shows up on them
	// before this machine's own daemon is restarted.
	for _, t := range targets {
		if !t.active() || t.Local {
			continue
		}
		if err := updateRemote(ctx, d, t, bins[t.Platform], version); err != nil {
			failed++
			fmt.Fprintf(d.Out, "%s: failed: %v\n", t.Host, err)
		}
	}
	for _, t := range targets {
		if !t.active() || !t.Local {
			continue
		}
		if err := updateLocal(d, bins[t.Platform], version); err != nil {
			failed++
			fmt.Fprintf(d.Out, "%s: failed: %v\n", t.Host, err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d machine(s) were not updated", failed)
	}
	return nil
}

func planTargets(d *updateDeps, o updateOptions, version string) ([]updateTarget, error) {
	var targets []updateTarget
	if !o.SkipLocal {
		t := updateTarget{Host: d.LocalHost + " (this machine)", Local: true, Platform: d.Platform, Current: d.Current}
		if !d.Platform.IsSupported() {
			t.Skip = "no release for " + d.Platform.String()
		} else if !d.Always && d.Current == version {
			t.Skip = "up to date"
		}
		targets = append(targets, t)
	}
	if o.Hosts == "" {
		return targets, nil
	}
	known, err := d.Hosts()
	if err != nil {
		return nil, err
	}
	var picked []fleet.HostFile
	for _, h := range known {
		if !strings.EqualFold(h.Host, d.LocalHost) {
			picked = append(picked, h)
		}
	}
	if o.Hosts != "all" {
		var sel []fleet.HostFile
		seen := map[string]bool{}
		for name := range strings.SplitSeq(o.Hosts, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			if seen[key] {
				continue
			}
			seen[key] = true
			if strings.EqualFold(name, d.LocalHost) {
				// Local is already included unless --skip-local was set.
				continue
			}
			found := false
			for _, h := range picked {
				if strings.EqualFold(h.Host, name) {
					sel = append(sel, h)
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("unknown host %q; known: %s", name, hostNames(picked))
			}
		}
		picked = sel
	}
	for _, h := range picked {
		t := updateTarget{Host: h.Host, Addr: h.Addr, Platform: release.Platform{OS: h.OS, Arch: h.Arch}, Current: h.Version}
		switch {
		case !h.Connected:
			t.Skip = "offline"
		case h.OS == "" || h.Arch == "":
			t.Skip = "daemon too old to update remotely; update it by hand once"
		case !t.Platform.IsSupported():
			t.Skip = "no release for " + t.Platform.String()
		case !d.Always && h.Version == version:
			t.Skip = "up to date"
		}
		targets = append(targets, t)
	}
	return targets, nil
}

func hostNames(hs []fleet.HostFile) string {
	if len(hs) == 0 {
		return "none"
	}
	n := make([]string, len(hs))
	for i, h := range hs {
		n[i] = h.Host
	}
	return strings.Join(n, ", ")
}

func platformList(ps []release.Platform) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return strings.Join(s, ", ")
}

func printPlan(w io.Writer, targets []updateTarget, version string) {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "HOST\tPLATFORM\tVERSION\t")
	for _, t := range targets {
		plat := t.Platform.String()
		if t.Platform == (release.Platform{}) {
			plat = "?"
		}
		cur := t.Current
		if cur == "" {
			cur = "?"
		}
		change := clean(cur) + " -> " + clean(version)
		if !t.active() {
			change = clean(cur) + "  (skipped: " + t.Skip + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t\n", clean(t.Host), plat, change)
	}
	_ = tw.Flush()
}

func confirm(in io.Reader, out io.Writer) (bool, error) {
	fmt.Fprint(out, "Proceed? [y/N] ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false, errors.New("no answer on stdin; use --yes to run without asking")
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

func updateLocal(d *updateDeps, bin []byte, version string) error {
	exe, err := d.Executable()
	if err != nil {
		return err
	}
	if err := install.Replace(exe, bin); err != nil {
		return err
	}
	fmt.Fprintf(d.Out, "%s: installed %s to %s (previous binary kept as %s.old)\n", d.LocalHost, version, exe, exe)
	restarted, err := d.RestartLocal()
	switch {
	case err != nil:
		return fmt.Errorf("installed, but restarting the service failed: %w (try `telepane service restart`)", err)
	case restarted:
		fmt.Fprintf(d.Out, "%s: service restarted\n", d.LocalHost)
	default:
		fmt.Fprintf(d.Out, "%s: no service installed; restart the daemon yourself (or run `telepane service install`)\n", d.LocalHost)
	}
	return nil
}

func updateRemote(ctx context.Context, d *updateDeps, t updateTarget, bin []byte, version string) error {
	if err := install.CheckPlatformBytes(bin, t.Platform.OS, t.Platform.Arch); err != nil {
		return err
	}
	if len(bin) == 0 {
		return errors.New("empty binary")
	}
	var res *wire.InstallBinaryResult
	if d.UploadAll != nil {
		var err error
		res, err = d.UploadAll(ctx, t.Addr, bin, version, func(sent, total int) {
			fmt.Fprintf(d.Out, "%s: sent %d of %d bytes\n", t.Host, sent, total)
		})
		if err != nil {
			if rpcclient.IsUnknownMethod(err) {
				return errors.New("daemon too old to update remotely; update it by hand once")
			}
			return err
		}
	} else {
		id := make([]byte, 8)
		if _, err := rand.Read(id); err != nil {
			return err
		}
		sum := sha256.Sum256(bin)
		for off := 0; off < len(bin) || off == 0; {
			end := min(off+wire.InstallChunkSize, len(bin))
			p := wire.InstallBinaryParams{Upload: hex.EncodeToString(id), Offset: int64(off), Data: bin[off:end]}
			if off == 0 {
				p.Size, p.SHA256, p.Version = int64(len(bin)), sum[:], version
			}
			var err error
			res, err = d.Upload(ctx, t.Addr, p)
			if err != nil {
				if rpcclient.IsUnknownMethod(err) {
					return errors.New("daemon too old to update remotely; update it by hand once")
				}
				return err
			}
			fmt.Fprintf(d.Out, "%s: sent %d of %d bytes\n", t.Host, end, len(bin))
			off = end
		}
	}
	switch {
	case !res.Done:
		return errors.New("the daemon did not finish the installation")
	case res.Restarting:
		fmt.Fprintf(d.Out, "%s: installed %s, daemon restarting\n", t.Host, version)
	default:
		fmt.Fprintf(d.Out, "%s: installed %s; its daemon does not run under a service manager, restart it by hand\n", t.Host, version)
	}
	return nil
}
