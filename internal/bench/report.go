package bench

import (
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
)

// PathResult is what one path measured in one scenario.
type PathResult struct {
	// HitsMs are the latencies of the samples whose token arrived.
	HitsMs []float64 `json:"hits_ms,omitempty"`
	// Misses are the samples whose token had not arrived after TimeoutMs.
	Misses int `json:"misses"`
	// CatchUpMs holds one value per catch-up repetition; a repetition that
	// timed out holds -1.
	CatchUpMs []float64 `json:"catch_up_ms,omitempty"`
}

// Scenario is one row of the report.
type Scenario struct {
	Name      string     `json:"name"`
	Telepane  PathResult `json:"telepane"`
	Baseline  PathResult `json:"baseline"`
	RateBytes int        `json:"rate_bytes,omitempty"`
}

// FrameResult is what the frames scenario measured: the viewer attached to a
// pane that repaints faster than telepane sends frames. CPU values are a share
// of one core in percent, and -1 where they could not be read.
type FrameResult struct {
	RateBytes int     `json:"rate_bytes"`
	Seconds   float64 `json:"seconds"`
	// SourceFPS is how often the load program repaints, FPS how often the
	// viewer paints.
	SourceFPS float64 `json:"source_fps"`
	FPS       float64 `json:"fps"`
	// TmuxCPUPct is the remote tmux server with the viewer attached,
	// TmuxIdleCPUPct the same server and load with no viewer.
	TmuxCPUPct     float64 `json:"tmux_cpu_pct"`
	TmuxIdleCPUPct float64 `json:"tmux_idle_cpu_pct"`
	DaemonCPUPct   float64 `json:"daemon_cpu_pct"`
	// WireKbit is the traffic in both directions, with TCP/IP headers.
	WireKbit float64 `json:"wire_kbit"`
}

// ProfileResult is everything measured on one link profile.
type ProfileResult struct {
	Profile    string     `json:"profile"`
	Netem      string     `json:"netem"`
	PingAvgMs  float64    `json:"ping_avg_ms"`
	PingLoss   float64    `json:"ping_loss_pct"`
	Scenarios  []Scenario `json:"scenarios"`
	Samples    int        `json:"samples"`
	Warmup     int        `json:"warmup"`
	TimeoutMs  float64    `json:"timeout_ms"`
	PaneSize   string     `json:"pane_size"`
	Interkey   string     `json:"interkey"`
	CatchUpRun int        `json:"catch_up_reps"`
	// ScrollLines is the lines per second of the scroll scenario, when run.
	ScrollLines int `json:"scroll_lines,omitempty"`
	// Frames is nil when the frames scenario did not run.
	Frames *FrameResult `json:"frames,omitempty"`
}

// Quantile returns the q-quantile (nearest rank) over all samples, counting a
// miss as slower than every hit. ok is false when that rank is a miss.
func (r PathResult) Quantile(q float64) (ms float64, ok bool) {
	n := len(r.HitsMs) + r.Misses
	if n == 0 {
		return 0, false
	}
	idx := int(math.Ceil(q*float64(n))) - 1
	idx = max(idx, 0)
	if idx >= len(r.HitsMs) {
		return 0, false
	}
	s := slices.Clone(r.HitsMs)
	sort.Float64s(s)
	return s[idx], true
}

// Max is the slowest hit; ok is false when there are misses.
func (r PathResult) Max() (ms float64, ok bool) {
	if len(r.HitsMs) == 0 {
		return 0, false
	}
	return slices.Max(r.HitsMs), r.Misses == 0
}

func fmtMs(ms float64, ok bool, timeout float64) string {
	if !ok {
		return fmt.Sprintf(">%.0f", timeout)
	}
	return fmt.Sprintf("%.0f", ms)
}

func fmtCatch(r PathResult, timeout float64) string {
	if len(r.CatchUpMs) == 0 {
		return "-"
	}
	s := slices.Clone(r.CatchUpMs)
	for i, v := range s {
		if v < 0 {
			s[i] = math.Inf(1)
		}
	}
	sort.Float64s(s)
	med := s[len(s)/2]
	mx := s[len(s)-1]
	f := func(v float64) string {
		if math.IsInf(v, 1) {
			return fmt.Sprintf(">%.0f", timeout)
		}
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%s (max %s)", f(med), f(mx))
}

func pathCols(r PathResult, quantiles bool, timeout float64) []string {
	if !quantiles {
		return []string{"-", "-", "-", "-", "-", fmtCatch(r, timeout)}
	}
	var c []string
	for _, q := range []float64{0.5, 0.95, 0.99} {
		ms, ok := r.Quantile(q)
		c = append(c, fmtMs(ms, ok, timeout))
	}
	ms, ok := r.Max()
	c = append(c, fmtMs(ms, ok, timeout), fmt.Sprint(r.Misses), "-")
	return c
}

// WriteTable renders the results as a Markdown table, followed by how they
// were obtained.
func WriteTable(w io.Writer, results []ProfileResult, date string) {
	fmt.Fprintf(w, "| profile | ping RTT ms | scenario | tp p50 | tp p95 | tp p99 | tp max | tp miss | tp catch-up ms | ssh p50 | ssh p95 | ssh p99 | ssh max | ssh miss | ssh catch-up ms |\n")
	fmt.Fprintf(w, "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, p := range results {
		for _, s := range p.Scenarios {
			quant := s.Name != "catch-up"
			row := []string{p.Profile, fmt.Sprintf("%.1f", p.PingAvgMs), s.Name}
			row = append(row, pathCols(s.Telepane, quant, p.TimeoutMs)...)
			row = append(row, pathCols(s.Baseline, quant, p.TimeoutMs)...)
			fmt.Fprintf(w, "| %s |\n", strings.Join(row, " | "))
		}
	}
	if len(results) == 0 {
		return
	}
	p := results[0]
	fmt.Fprintf(w, "\nDate: %s. `tp` is `telepane attach` through a pty; `ssh` is the byte-stream baseline (tmux attach in a pty on the remote end, copied over one TCP connection with TCP_NODELAY to a local end in a pty, no crypto).\n", date)
	fmt.Fprintf(w, "Latency is the time from writing the last byte of a 5-byte token to the complete token appearing in the bytes coming back, in ms. %d samples per cell after %d warm-up samples, one byte every %s, per-sample timeout %.0f ms; a miss counts as slower than every hit and a percentile that falls on a miss is shown as `>%.0f`. Pane size %s on both paths.\n",
		p.Samples, p.Warmup, p.Interkey, p.TimeoutMs, p.TimeoutMs, p.PaneSize)
	fmt.Fprintf(w, "Scenarios: quiet screen; stream = the load program repainting at 500 kB/s; catch-up = the stream is stopped and the table shows the time from stopping it until its final marker shows (median of %d runs, slowest in brackets), which includes the one-way delay of the link.\n", p.CatchUpRun)
	if p.ScrollLines > 0 {
		fmt.Fprintf(w, "scroll = the load program stays on the main screen and %d new lines a second scroll through it, as the output of a build or an agent does; telepane also copies every line that leaves the top into the local terminal's scrollback, which the other scenarios, on the alternate screen, never need.\n", p.ScrollLines)
	}
	fmt.Fprintf(w, "Ping RTT is the average of `ping -c 20` over the shaped loopback inside the namespace. netem arguments per profile:")
	for _, p := range results {
		n := p.Netem
		if n == "" {
			n = "none"
		}
		fmt.Fprintf(w, " %s: %s;", p.Profile, n)
	}
	fmt.Fprintln(w)
	writeFrames(w, results)
}

func fmtPct(v float64) string {
	if v < 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", v)
}

// writeFrames renders the frames scenario of the profiles that ran it.
func writeFrames(w io.Writer, results []ProfileResult) {
	var first *FrameResult
	for _, p := range results {
		if p.Frames != nil {
			first = p.Frames
			break
		}
	}
	if first == nil {
		return
	}
	fmt.Fprintf(w, "\n| profile | ping RTT ms | load repaints/s | viewer paints/s | tmux CPU %% | tmux CPU %% without viewer | daemon CPU %% | link kbit/s |\n")
	fmt.Fprintf(w, "|---|---|---|---|---|---|---|---|\n")
	for _, p := range results {
		f := p.Frames
		if f == nil {
			continue
		}
		kbit := "-"
		if f.WireKbit >= 0 {
			kbit = fmt.Sprintf("%.0f", f.WireKbit)
		}
		fmt.Fprintf(w, "| %s | %.1f | %.0f | %.0f | %s | %s | %s | %s |\n", p.Profile, p.PingAvgMs,
			f.SourceFPS, f.FPS, fmtPct(f.TmuxCPUPct), fmtPct(f.TmuxIdleCPUPct), fmtPct(f.DaemonCPUPct), kbit)
	}
	fmt.Fprintf(w, "\nFrames: the load program repaints at %d kB/s, faster than telepane sends frames, and the viewer's paints are counted for %.0f s. CPU is a share of one core: the remote tmux server with the viewer attached and with the same load but no viewer, and the telepane daemon. Link traffic is both directions with TCP/IP headers.\n",
		first.RateBytes/1000, first.Seconds)
}
