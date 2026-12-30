package bench

import (
	"os/exec"
	"time"
)

// ProbeResult is what Probe measured against a pane on a real machine.
type ProbeResult struct {
	Target string     `json:"target"`
	Typing PathResult `json:"typing"`
	// FPS is the viewer's paints per second over the Seconds the typing took.
	FPS     float64 `json:"fps"`
	Seconds float64 `json:"seconds"`
	Samples int     `json:"samples"`
	Warmup  int     `json:"warmup"`
	// TimeoutMs is the per-sample limit after which a token counts as missed.
	TimeoutMs float64 `json:"timeout_ms"`
}

// Probe measures typing latency and the paint rate over a real link. It runs
// `telepane attach target` in a pty, the way RunProfile does, but against a
// pane that already exists and through the daemons that are really installed.
// The pane must be running the load program (benchload), whose echo is what
// the tokens are found by; start it with -rate 0 for a quiet screen.
func Probe(telepane, target string, samples, warmup int, timeout time.Duration) (*ProbeResult, error) {
	cmd := exec.Command(telepane, "attach", "--predict", "never", target)
	cmd.Env = append(cleanEnv(), "TERM=xterm-256color")
	c, err := StartClient(cmd)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := c.Ready(20 * time.Second); err != nil {
		return nil, err
	}
	time.Sleep(time.Second)
	res := &ProbeResult{Target: target, Samples: samples, Warmup: warmup, TimeoutMs: float64(timeout.Milliseconds())}
	p0, t0 := c.Paints(), time.Now()
	res.Typing, err = measureTyping(c, NewTypist(), 'k', warmup, samples, timeout)
	if err != nil {
		return nil, err
	}
	res.Seconds = time.Since(t0).Seconds()
	res.FPS = float64(c.Paints()-p0) / res.Seconds
	return res, nil
}
