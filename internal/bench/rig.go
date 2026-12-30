package bench

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Config says what to run and with which binaries.
type Config struct {
	Dir      string // scratch directory; tmux sockets live here
	Telepane string // telepane binary
	Load     string // benchload binary
	Self     string // this benchmark binary, for the baseline's two ends
	Samples  int
	Warmup   int
	Reps     int // catch-up repetitions
	Rate     int // bytes per second of the stream scenario
	Timeout  time.Duration
	Log      io.Writer
	// FrameRate is the bytes per second of the frames scenario, which must
	// repaint faster than telepane sends frames. FrameTime is how long that
	// scenario counts paints; zero skips it.
	FrameRate int
	FrameTime time.Duration
	// NoBaseline measures the telepane path only.
	NoBaseline bool
	// ScrollLines is the lines per second of the scroll scenario, in which
	// the load program stays on the main screen; zero skips it.
	ScrollLines int
	// Prefill is how many lines of history the pane of the scroll scenario
	// has before the viewer attaches. With it the scenario starts typing at
	// once, while that history is still being fetched.
	Prefill int
	// AttachArgs are extra arguments for `telepane attach`.
	AttachArgs []string
	// Only, when not empty, names the one scenario to run.
	Only string
}

// runs reports whether the scenario called name is to be run.
func (c Config) runs(name string) bool { return c.Only == "" || c.Only == name }

// kinds are the paths to measure.
func (c Config) kinds() []Kind {
	if c.NoBaseline {
		return []Kind{Telepane}
	}
	return []Kind{Telepane, Baseline}
}

// tmux is an isolated tmux server on its own socket. Nothing in this package
// reaches any other tmux server: every call names the socket.
type tmux struct{ socket string }

func (t tmux) run(args ...string) (string, error) {
	cmd := exec.Command("tmux", append([]string{"-S", t.socket}, args...)...)
	cmd.Env = cleanEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimRight(string(out), "\n"), nil
}

// start starts the server. Its panes keep history rows of history.
func (t tmux) start(history int) error {
	if _, err := t.run("-f", "/dev/null", "new-session", "-d", "-s", "keep", "-x", "100", "-y", "30", "sleep 86400"); err != nil {
		return err
	}
	for _, o := range [][]string{
		{"default-shell", "/bin/sh"},
		{"status", "off"},
		{"escape-time", "0"},
		{"history-limit", strconv.Itoa(history)},
	} {
		if _, err := t.run("set-option", "-g", o[0], o[1]); err != nil {
			return err
		}
	}
	return nil
}

func (t tmux) kill() { _, _ = t.run("kill-server") }

// Rig holds the remote side of a run: two tmux servers, one for each path so
// they cannot disturb each other, and the telepane daemon on the first.
type Rig struct {
	cfg    Config
	tp, bl tmux
	daemon *exec.Cmd
	addr   string
	seq    int
}

var addrRe = regexp.MustCompile(`addr=(\S+)`)

// NewRig starts both tmux servers and the daemon.
func NewRig(cfg Config) (*Rig, error) {
	r := &Rig{cfg: cfg,
		tp: tmux{filepath.Join(cfg.Dir, "tp.s")},
		bl: tmux{filepath.Join(cfg.Dir, "bl.s")},
	}
	// Room for the history the scroll scenario starts with.
	history := max(2000, cfg.Prefill+1000)
	if err := r.tp.start(history); err != nil {
		return nil, err
	}
	if err := r.bl.start(history); err != nil {
		r.Close()
		return nil, err
	}
	cmd := exec.Command(cfg.Telepane, "daemon", "--listen", "127.0.0.1:0", "--insecure-no-auth", "--tmux-socket-path", r.tp.socket)
	cmd.Env = r.telepaneEnv()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		r.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		r.Close()
		return nil, err
	}
	r.daemon = cmd
	addr := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if m := addrRe.FindStringSubmatch(sc.Text()); m != nil && strings.Contains(sc.Text(), "listening") {
				select {
				case addr <- m[1]:
				default:
				}
			}
			if strings.Contains(sc.Text(), "level=ERROR") {
				fmt.Fprintln(cfg.Log, "daemon:", sc.Text())
			}
		}
	}()
	select {
	case r.addr = <-addr:
	case <-time.After(10 * time.Second):
		r.Close()
		return nil, fmt.Errorf("daemon did not report its address")
	}
	return r, nil
}

func (r *Rig) telepaneEnv() []string {
	return append(cleanEnv(),
		"TELEPANE_REQUIRE_SOCKET=1",
		"TELEPANE_CONFIG="+filepath.Join(r.cfg.Dir, "telepane.toml"),
		"TELEPANE_RUNTIME_DIR="+filepath.Join(r.cfg.Dir, "rt"),
		"TERM=xterm-256color",
	)
}

// Close stops the daemon and both tmux servers.
func (r *Rig) Close() {
	if r.daemon != nil && r.daemon.Process != nil {
		_ = r.daemon.Process.Signal(syscall.SIGTERM)
		t := time.AfterFunc(3*time.Second, func() { _ = r.daemon.Process.Kill() })
		_ = r.daemon.Wait()
		t.Stop()
	}
	r.tp.kill()
	r.bl.kill()
}

// Kind names a measured path.
type Kind string

// The two paths.
const (
	Telepane Kind = "telepane"
	Baseline Kind = "baseline"
)

// instance is one path attached to a fresh remote pane running the load
// program.
type instance struct {
	client  *Client
	loadPID int
	size    string
	closers []func()
}

func (i *instance) close() {
	if i.client != nil {
		i.client.Close()
	}
	for _, c := range slicesReverse(i.closers) {
		c()
	}
}

func slicesReverse(s []func()) []func() {
	out := make([]func(), len(s))
	for i, f := range s {
		out[len(s)-1-i] = f
	}
	return out
}

// settle waits until nothing has crossed the link for a moment. A path that
// was just closed can leave a queue behind on a rate-limited profile: netem
// holds up to 100 packets, which take 4.7 s to drain at 256 kbit/s, and
// whatever is measured next would wait behind them.
func (r *Rig) settle() {
	const quiet, limit = 300 * time.Millisecond, 20 * time.Second
	last, ok := loopbackBytes()
	if !ok {
		return
	}
	start := time.Now()
	since := start
	for time.Since(start) < limit {
		time.Sleep(50 * time.Millisecond)
		n, _ := loopbackBytes()
		if n != last {
			last, since = n, time.Now()
			continue
		}
		if time.Since(since) >= quiet {
			return
		}
	}
	r.logf("link still busy after %v", limit)
}

// open creates a remote pane running the load program at rate and attaches the
// path to it, once the link is idle.
func (r *Rig) open(kind Kind, rate int) (*instance, error) {
	return r.openLoad(kind, "-rate "+strconv.Itoa(rate))
}

// openLoad is open with the load program's flags given.
func (r *Rig) openLoad(kind Kind, flags string) (*instance, error) {
	r.settle()
	r.seq++
	name := "b" + strconv.Itoa(r.seq)
	t := r.tp
	if kind == Baseline {
		t = r.bl
	}
	load := fmt.Sprintf("exec %s %s", r.cfg.Load, flags)
	pane, err := t.run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", name, "-x", "100", "-y", "30", load)
	if err != nil {
		return nil, err
	}
	inst := &instance{}
	inst.closers = append(inst.closers, func() { _, _ = t.run("kill-session", "-t", name) })
	pid, err := t.run("display-message", "-p", "-t", pane, "#{pane_pid}")
	if err != nil {
		inst.close()
		return nil, err
	}
	inst.loadPID, _ = strconv.Atoi(pid)

	var cmd *exec.Cmd
	switch kind {
	case Telepane:
		// Disable local echo by default so the benchmark measures remote echo
		// latency; AttachArgs can still override --predict.
		args := append([]string{"attach", "--addr", r.addr, "--predict", "never"}, r.cfg.AttachArgs...)
		cmd = exec.Command(r.cfg.Telepane, append(args, pane)...)
		cmd.Env = r.telepaneEnv()
	default:
		sshd, addr, err := startSSHD(r.cfg.Self, t.socket, name)
		if err != nil {
			inst.close()
			return nil, err
		}
		inst.closers = append(inst.closers, func() { _ = sshd.Process.Kill(); _ = sshd.Wait() })
		cmd = exec.Command(r.cfg.Self, "ssh", "-addr", addr)
		cmd.Env = append(cleanEnv(), "TERM=xterm-256color")
	}
	c, err := StartClient(cmd)
	if err != nil {
		inst.close()
		return nil, err
	}
	inst.client = c
	if err := c.Ready(15 * time.Second); err != nil {
		inst.close()
		return nil, err
	}
	time.Sleep(500 * time.Millisecond)
	inst.size, _ = t.run("display-message", "-p", "-t", pane, "#{pane_width}x#{pane_height}")
	return inst, nil
}

func (r *Rig) logf(format string, a ...any) {
	fmt.Fprintf(r.cfg.Log, format+"\n", a...)
}

// measure types warm-up tokens, then n measured ones.
func (r *Rig) measure(inst *instance, ty *Typist, letter byte, n int) (PathResult, error) {
	return measureTyping(inst.client, ty, letter, r.cfg.Warmup, n, r.cfg.Timeout)
}

// measureTyping types warmup tokens into c, then n measured ones.
func measureTyping(c *Client, ty *Typist, letter byte, warmup, n int, timeout time.Duration) (PathResult, error) {
	var res PathResult
	cnt := 0
	next := func() string { cnt++; return Token(letter, cnt) }
	for range warmup {
		if _, _, err := ty.Sample(c, next(), timeout); err != nil {
			return res, err
		}
	}
	for range n {
		lat, ok, err := ty.Sample(c, next(), timeout)
		if err != nil {
			return res, err
		}
		if ok {
			res.HitsMs = append(res.HitsMs, float64(lat.Microseconds())/1000)
		} else {
			res.Misses++
		}
	}
	return res, nil
}

// catchUp streams for a while, stops the load program and returns the time
// until the final marker shows, or -1.
func (r *Rig) catchUp(kind Kind) (float64, error) {
	inst, err := r.open(kind, r.cfg.Rate)
	if err != nil {
		return 0, err
	}
	defer inst.close()
	time.Sleep(5 * time.Second)
	inst.client.Drain()
	t0 := time.Now()
	if err := syscall.Kill(inst.loadPID, syscall.SIGUSR1); err != nil {
		return 0, err
	}
	at, ok := inst.client.Await("zzfinal", 60*time.Second)
	if !ok {
		return -1, nil
	}
	return float64(at.Sub(t0).Microseconds()) / 1000, nil
}

// RunProfile runs every scenario on the link the process is currently in.
func RunProfile(ctx context.Context, cfg Config, p Profile) (*ProfileResult, error) {
	res := &ProfileResult{
		Profile: p.Name, Netem: p.Netem, Samples: cfg.Samples, Warmup: cfg.Warmup,
		TimeoutMs: float64(cfg.Timeout.Milliseconds()), PaneSize: fmt.Sprintf("%dx%d", Cols, Rows),
		CatchUpRun: cfg.Reps,
	}
	var err error
	res.PingAvgMs, res.PingLoss, err = Ping(20)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(cfg.Log, "[%s] ping avg %.1f ms, loss %.0f%%\n", p.Name, res.PingAvgMs, res.PingLoss)
	r, err := NewRig(cfg)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	ty := NewTypist()
	res.Interkey = ty.Interkey.String() + " (+/-25%)"

	scenarios := []struct {
		name  string
		rate  int
		flags string
	}{
		{"quiet", 0, "-rate 0"},
		{"stream", cfg.Rate, "-rate " + strconv.Itoa(cfg.Rate)},
	}
	if cfg.ScrollLines > 0 {
		res.ScrollLines = cfg.ScrollLines
		scenarios = append(scenarios, struct {
			name  string
			rate  int
			flags string
		}{"scroll", 0, "-scroll " + strconv.Itoa(cfg.ScrollLines) + " -prefill " + strconv.Itoa(cfg.Prefill)})
	}
	for _, sc := range scenarios {
		if !cfg.runs(sc.name) {
			continue
		}
		s := Scenario{Name: sc.name, RateBytes: sc.rate}
		for _, k := range cfg.kinds() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			inst, err := r.openLoad(k, sc.flags)
			if err != nil {
				return nil, fmt.Errorf("%s/%s: %w", sc.name, k, err)
			}
			if inst.size != res.PaneSize {
				r.logf("[%s] WARNING %s pane is %s, not %s", p.Name, k, inst.size, res.PaneSize)
			}
			if sc.name != "quiet" && (sc.name != "scroll" || cfg.Prefill == 0) {
				time.Sleep(3 * time.Second)
			}
			pr, err := r.measure(inst, NewTypist(), 'k', cfg.Samples)
			inst.close()
			if err != nil {
				return nil, fmt.Errorf("%s/%s: %w", sc.name, k, err)
			}
			p50, _ := pr.Quantile(0.5)
			r.logf("[%s] %s %s: %d hits, %d misses, p50 %.0f ms", p.Name, sc.name, k, len(pr.HitsMs), pr.Misses, p50)
			if k == Telepane {
				s.Telepane = pr
			} else {
				s.Baseline = pr
			}
		}
		res.Scenarios = append(res.Scenarios, s)
	}

	cu := Scenario{Name: "catch-up", RateBytes: cfg.Rate}
	reps := cfg.Reps
	if !cfg.runs(cu.Name) {
		reps = 0
	}
	for range reps {
		for _, k := range cfg.kinds() {
			ms, err := r.catchUp(k)
			if err != nil {
				return nil, fmt.Errorf("catch-up/%s: %w", k, err)
			}
			r.logf("[%s] catch-up %s: %.0f ms", p.Name, k, ms)
			if k == Telepane {
				cu.Telepane.CatchUpMs = append(cu.Telepane.CatchUpMs, ms)
			} else {
				cu.Baseline.CatchUpMs = append(cu.Baseline.CatchUpMs, ms)
			}
		}
	}
	if reps > 0 {
		res.Scenarios = append(res.Scenarios, cu)
	}

	if cfg.FrameTime > 0 && cfg.runs("frames") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if res.Frames, err = r.frames(); err != nil {
			return nil, fmt.Errorf("frames: %w", err)
		}
		f := res.Frames
		r.logf("[%s] frames: %.0f paints/s of %.0f repaints/s, tmux cpu %.1f%% (%.1f%% without a viewer), daemon cpu %.1f%%, %.0f kbit/s",
			p.Name, f.FPS, f.SourceFPS, f.TmuxCPUPct, f.TmuxIdleCPUPct, f.DaemonCPUPct, f.WireKbit)
	}
	return res, nil
}

// sourceRate runs the load program on its own in a pty and returns how many
// repaints per second it makes at rate.
func (r *Rig) sourceRate(rate int) (float64, error) {
	cmd := exec.Command(r.cfg.Load, "-rate", strconv.Itoa(rate))
	cmd.Env = append(cleanEnv(), "TERM=xterm-256color")
	c, err := StartClient(cmd)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	time.Sleep(500 * time.Millisecond)
	p0, t0 := c.Paints(), time.Now()
	time.Sleep(2 * time.Second)
	return float64(c.Paints()-p0) / time.Since(t0).Seconds(), nil
}

// usage is a reading of every counter the frames scenario compares.
type usage struct {
	at             time.Time
	paints         int64
	tmux, daemon   time.Duration
	wire           uint64
	tmuxOK, wireOK bool
	daemonOK       bool
}

func (r *Rig) usage(c *Client, tmuxPID int) usage {
	u := usage{at: time.Now()}
	if c != nil {
		u.paints = c.Paints()
	}
	u.tmux, u.tmuxOK = procCPU(tmuxPID)
	u.daemon, u.daemonOK = procCPU(r.daemon.Process.Pid)
	u.wire, u.wireOK = loopbackBytes()
	return u
}

// cpuPct is the share of one core used between two readings, or -1.
func cpuPct(a, b time.Duration, ok bool, secs float64) float64 {
	if !ok || secs <= 0 {
		return -1
	}
	return 100 * (b - a).Seconds() / secs
}

// frames attaches the viewer to a pane that repaints faster than any frame
// rate and counts the viewer's paints, the CPU time of the tmux server and the
// daemon, and the bytes on the link. It then measures the tmux server again
// with the viewer gone, which is what parsing the load program's output costs
// on its own.
func (r *Rig) frames() (*FrameResult, error) {
	res := &FrameResult{RateBytes: r.cfg.FrameRate, WireKbit: -1}
	var err error
	if res.SourceFPS, err = r.sourceRate(r.cfg.FrameRate); err != nil {
		return nil, err
	}
	inst, err := r.open(Telepane, r.cfg.FrameRate)
	if err != nil {
		return nil, err
	}
	defer inst.close()
	pid, err := r.tp.run("display-message", "-p", "#{pid}")
	if err != nil {
		return nil, err
	}
	tmuxPID, _ := strconv.Atoi(pid)

	time.Sleep(3 * time.Second)
	a := r.usage(inst.client, tmuxPID)
	time.Sleep(r.cfg.FrameTime)
	b := r.usage(inst.client, tmuxPID)
	secs := b.at.Sub(a.at).Seconds()
	res.Seconds = secs
	res.FPS = float64(b.paints-a.paints) / secs
	res.TmuxCPUPct = cpuPct(a.tmux, b.tmux, a.tmuxOK && b.tmuxOK, secs)
	res.DaemonCPUPct = cpuPct(a.daemon, b.daemon, a.daemonOK && b.daemonOK, secs)
	if a.wireOK && b.wireOK {
		res.WireKbit = float64(b.wire-a.wire) * 8 / 1000 / secs
	}

	inst.client.Close()
	inst.client = nil
	time.Sleep(time.Second)
	c := r.usage(nil, tmuxPID)
	time.Sleep(3 * time.Second)
	d := r.usage(nil, tmuxPID)
	res.TmuxIdleCPUPct = cpuPct(c.tmux, d.tmux, c.tmuxOK && d.tmuxOK, d.at.Sub(c.at).Seconds())
	return res, nil
}
