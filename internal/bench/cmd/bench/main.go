// Command bench is the telepane latency benchmark. It is not part of the test
// suite: scripts/bench.sh builds it and runs `bench run` once per link profile
// inside a private network namespace, then `bench report` to make the table.
//
//	bench run -profile NAME -telepane BIN -load BIN -json FILE
//	bench report -out FILE FILE...
//	bench probe -telepane BIN -target HOST:%N   measure a real link
//	bench netem NAME          print the netem arguments of a profile
//	bench sshd ...            baseline remote end (started by run)
//	bench ssh ...             baseline local end (started by run)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/danhper/telepane/internal/bench"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bench run|report|probe|netem|sshd|ssh ...")
		os.Exit(2)
	}
	var err error
	args := os.Args[2:]
	switch os.Args[1] {
	case "run":
		err = runCmd(args)
	case "report":
		err = reportCmd(args)
	case "probe":
		err = probeCmd(args)
	case "netem":
		err = netemCmd(args)
	case "sshd":
		fs := flag.NewFlagSet("sshd", flag.ExitOnError)
		listen := fs.String("listen", "127.0.0.1:0", "address")
		socket := fs.String("socket", "", "tmux socket path")
		session := fs.String("session", "", "tmux session")
		_ = fs.Parse(args)
		err = bench.RunSSHD(*listen, *socket, *session)
	case "ssh":
		fs := flag.NewFlagSet("ssh", flag.ExitOnError)
		addr := fs.String("addr", "", "sshd address")
		_ = fs.Parse(args)
		err = bench.RunSSH(*addr)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func netemCmd(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: bench netem PROFILE")
	}
	p, err := bench.ProfileByName(args[0])
	if err != nil {
		return err
	}
	fmt.Println(p.Netem)
	return nil
}

func runCmd(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	profile := fs.String("profile", "lan", "link profile name")
	tele := fs.String("telepane", "", "telepane binary")
	load := fs.String("load", "", "benchload binary")
	dir := fs.String("dir", "", "scratch directory (short path; holds tmux sockets)")
	out := fs.String("json", "", "write the result as JSON to this file")
	samples := fs.Int("samples", 100, "measured samples per cell")
	warmup := fs.Int("warmup", 10, "warm-up samples per cell")
	reps := fs.Int("reps", 3, "catch-up repetitions")
	rate := fs.Int("rate", 500_000, "stream rate in bytes per second")
	timeout := fs.Duration("timeout", 3*time.Second, "per-sample timeout")
	frameRate := fs.Int("frame-rate", 2_000_000, "repaint rate of the frames scenario in bytes per second")
	frameTime := fs.Duration("frame-time", 10*time.Second, "how long the frames scenario counts paints; 0 skips it")
	noBaseline := fs.Bool("no-baseline", false, "measure telepane only, to compare two telepane builds")
	scrollLines := fs.Int("scroll-lines", 200, "lines per second of the scroll scenario; 0 skips it")
	prefill := fs.Int("prefill", 0, "lines of history the pane of the scroll scenario has before the viewer attaches; with it typing starts at once")
	scrollback := fs.Int("scrollback", -1, "pass --scrollback N to telepane attach; negative leaves its default")
	only := fs.String("only", "", "run only this scenario: quiet, stream, scroll, catch-up or frames")
	_ = fs.Parse(args)
	p, err := bench.ProfileByName(*profile)
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if *dir == "" {
		*dir, err = os.MkdirTemp("/tmp", "tpbench")
		if err != nil {
			return err
		}
		defer os.RemoveAll(*dir)
	}
	cfg := bench.Config{
		Dir: *dir, Telepane: abs(*tele), Load: abs(*load), Self: self,
		Samples: *samples, Warmup: *warmup, Reps: *reps, Rate: *rate, Timeout: *timeout,
		Log:       os.Stderr,
		FrameRate: *frameRate, FrameTime: *frameTime, NoBaseline: *noBaseline,
		ScrollLines: *scrollLines, Prefill: *prefill, Only: *only,
	}
	if *scrollback >= 0 {
		cfg.AttachArgs = []string{"--scrollback", strconv.Itoa(*scrollback)}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := bench.RunProfile(ctx, cfg, p)
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(res, "", " ")
	if *out != "" {
		return os.WriteFile(*out, b, 0o644)
	}
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}

// probeCmd measures a pane on a real machine through the installed daemons.
// The pane must run benchload: start one with
//
//	telepane new --host HOST --no-open -- /path/to/benchload -rate 500000
func probeCmd(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	tele := fs.String("telepane", "telepane", "telepane binary")
	target := fs.String("target", "", "pane to attach to, HOST:%N")
	out := fs.String("json", "", "write the result as JSON to this file")
	samples := fs.Int("samples", 60, "measured samples")
	warmup := fs.Int("warmup", 8, "warm-up samples")
	timeout := fs.Duration("timeout", 3*time.Second, "per-sample timeout")
	_ = fs.Parse(args)
	if *target == "" {
		return fmt.Errorf("probe: -target is required")
	}
	res, err := bench.Probe(*tele, *target, *samples, *warmup, *timeout)
	if err != nil {
		return err
	}
	q := func(p float64) string {
		ms, ok := res.Typing.Quantile(p)
		if !ok {
			return fmt.Sprintf(">%.0f", res.TimeoutMs)
		}
		return fmt.Sprintf("%.0f", ms)
	}
	fmt.Printf("%s: echo p50 %s ms, p95 %s ms, p99 %s ms, %d of %d missed, %.1f paints/s over %.0f s\n",
		res.Target, q(0.5), q(0.95), q(0.99), res.Typing.Misses, res.Samples, res.FPS, res.Seconds)
	if *out != "" {
		b, _ := json.MarshalIndent(res, "", " ")
		return os.WriteFile(*out, b, 0o644)
	}
	return nil
}

func abs(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

func reportCmd(args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	out := fs.String("out", "", "also write the table to this file")
	date := fs.String("date", time.Now().Format("2006-01-02"), "date to state")
	_ = fs.Parse(args)
	var results []bench.ProfileResult
	for _, f := range fs.Args() {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var r bench.ProfileResult
		if err := json.Unmarshal(b, &r); err != nil {
			return err
		}
		results = append(results, r)
	}
	w := io.Writer(os.Stdout)
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			return err
		}
		defer f.Close()
		w = io.MultiWriter(os.Stdout, f)
	}
	bench.WriteTable(w, results, *date)
	return nil
}
