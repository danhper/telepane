package tmuxctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// pinOption is the window option that records a pin, so that a daemon that
// died without unpinning can be cleaned up after.
const pinOption = "@telepane_pin"

// pinState is what is needed to put a window back as it was. It is stored as
// JSON in the window option.
type pinState struct {
	Owner  string `json:"owner"`
	Window string `json:"window"`
	Pane   string `json:"pane"`
	// Layout is #{window_layout} before the pin (the unzoomed layout).
	Layout string `json:"layout"`
	// WasZoomed and Active record the zoom state and the active pane (the
	// zoomed pane, when zoomed) before the pin.
	WasZoomed bool   `json:"was_zoomed"`
	Active    string `json:"active"`
	// WindowSize is the window's own window-size option before the pin; empty
	// when it was unset.
	WindowSize string `json:"window_size,omitempty"`
}

// Pin is a window held at a fixed size for one pane.
type Pin struct {
	st pinState
}

// Window returns the id of the pinned window.
func (p *Pin) Window() string { return p.st.Window }

// Pane returns the id of the pinned pane.
func (p *Pin) Pane() string { return p.st.Pane }

// Pin makes pane exactly cols x rows: it zooms the pane when its window has
// other panes, then resizes the window. The state needed to undo this is kept
// in the window option @telepane_pin together with owner, so SweepPins can
// release the window if this process dies. Pinning an already pinned window
// keeps the original saved state.
func (c *Control) Pin(ctx context.Context, pane string, cols, rows int, owner string) (*Pin, error) {
	if cols <= 0 || rows <= 0 {
		return nil, fmt.Errorf("tmuxctl: cannot pin to %dx%d", cols, rows)
	}
	info, err := c.windowInfo(ctx, pane)
	if err != nil {
		return nil, err
	}
	st := info.state(pane, owner)
	if info.saved != "" {
		var old pinState
		if err := json.Unmarshal([]byte(info.saved), &old); err == nil && old.Window == st.Window {
			st = old
			st.Owner = owner
			st.Pane = pane
		}
	}
	if err := c.setPinOption(ctx, st); err != nil {
		return nil, err
	}
	p := &Pin{st: st}
	if err := c.pinTo(ctx, p, info, cols, rows); err != nil {
		_ = c.Unpin(ctx, p)
		return nil, err
	}
	return p, nil
}

// Resize gives an existing pin a new size.
func (c *Control) Resize(ctx context.Context, p *Pin, cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("tmuxctl: cannot resize to %dx%d", cols, rows)
	}
	info, err := c.windowInfo(ctx, p.st.Pane)
	if err != nil {
		return err
	}
	return c.pinTo(ctx, p, info, cols, rows)
}

func (c *Control) pinTo(ctx context.Context, p *Pin, info *windowInfo, cols, rows int) error {
	var cmds []string
	w, pane := p.st.Window, p.st.Pane
	if info.panes > 1 {
		switch {
		case !info.zoomed:
			cmds = append(cmds, cmdLine("resize-pane", "-Z", "-t", pane))
		case info.active != pane:
			// Zoomed on another pane: move the zoom without unzooming.
			cmds = append(cmds, cmdLine("select-pane", "-Z", "-t", pane))
		}
	}
	cmds = append(cmds, cmdLine("resize-window", "-t", w, "-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows)))
	return firstError(c.Run(ctx, cmds...))
}

// Unpin restores automatic sizing, the zoom state and the saved layout, and
// removes the option.
func (c *Control) Unpin(ctx context.Context, p *Pin) error {
	return release(ctx, p.st, func(ctx context.Context, name string, args ...string) error {
		return firstError(c.Run(ctx, cmdLine(name, args...)))
	})
}

func (c *Control) setPinOption(ctx context.Context, st pinState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return firstError(c.Run(ctx, cmdLine("set-option", "-w", "-t", st.Window, pinOption, string(b))))
}

func firstError(res []Result, err error) error {
	if err != nil {
		return err
	}
	for _, r := range res {
		if r.Err != nil {
			return r.Err
		}
	}
	return nil
}

// release undoes a pin with best-effort steps: a step that fails (the layout no
// longer fits, a pane is gone) must not stop the later ones. The error of
// removing the option is returned, since that decides whether the window is
// still marked as pinned.
func release(ctx context.Context, st pinState, run func(ctx context.Context, name string, args ...string) error) error {
	w := st.Window
	if st.WindowSize != "" {
		_ = run(ctx, "set-option", "-w", "-t", w, "window-size", st.WindowSize)
	} else {
		_ = run(ctx, "set-option", "-wu", "-t", w, "window-size")
	}
	_ = run(ctx, "if-shell", "-F", "-t", w, "#{window_zoomed_flag}", "resize-pane -Z -t "+w)
	if st.Layout != "" {
		_ = run(ctx, "select-layout", "-t", w, st.Layout)
	}
	if st.Active != "" {
		_ = run(ctx, "select-pane", "-t", st.Active)
		if st.WasZoomed {
			_ = run(ctx, "resize-pane", "-Z", "-t", st.Active)
		}
	}
	return run(ctx, "set-option", "-wu", "-t", w, pinOption)
}

// windowInfo is the part of a window's state that pinning looks at.
type windowInfo struct {
	window, layout string
	zoomed         bool
	panes          int
	active         string
	windowSize     string // the window's own option, empty when unset
	saved          string // current @telepane_pin value
}

func (i *windowInfo) state(pane, owner string) pinState {
	return pinState{
		Owner: owner, Window: i.window, Pane: pane, Layout: i.layout,
		WasZoomed: i.zoomed, Active: i.active, WindowSize: i.windowSize,
	}
}

func (c *Control) windowInfo(ctx context.Context, pane string) (*windowInfo, error) {
	res, err := c.Run(ctx,
		cmdLine("display-message", "-p", "-t", pane,
			"#{pane_id}|#{window_id}|#{window_zoomed_flag}|#{window_panes}|#{window_layout}"),
		cmdLine("list-panes", "-t", pane, "-F", "#{pane_active} #{pane_id}"),
		cmdLine("show-options", "-wqv", "-t", pane, "window-size"),
		cmdLine("show-options", "-wqv", "-t", pane, pinOption),
	)
	if err != nil {
		return nil, err
	}
	if res[0].Err != nil {
		return nil, paneError(pane, res[0].Err)
	}
	for _, r := range res[1:] {
		if r.Err != nil {
			return nil, paneError(pane, r.Err)
		}
	}
	f := strings.SplitN(strings.Join(res[0].Lines, ""), "|", 5)
	if len(f) != 5 || f[0] != pane {
		return nil, fmt.Errorf("%w: %s", ErrNoPane, pane)
	}
	info := &windowInfo{window: f[1], zoomed: f[2] == "1", layout: f[4]}
	info.panes, _ = strconv.Atoi(f[3])
	for _, l := range res[1].Lines {
		if id, ok := strings.CutPrefix(l, "1 "); ok {
			info.active = id
		}
	}
	info.windowSize = strings.Join(res[2].Lines, "")
	info.saved = strings.Join(res[3].Lines, "")
	return info, nil
}

// SweepPins releases every window whose @telepane_pin owner is not alive. It
// is meant for daemon start and uses one-shot commands, not a control client.
func SweepPins(ctx context.Context, t Target, ownerAlive func(owner string) bool) (released int, err error) {
	out, err := t.Run(ctx, "list-windows", "-a", "-F", "#{window_id}|#{"+pinOption+"}")
	if err != nil {
		if !t.Running(ctx) {
			return 0, nil
		}
		return 0, err
	}
	run := func(ctx context.Context, name string, args ...string) error {
		_, err := t.Run(ctx, append([]string{name}, args...)...)
		return err
	}
	var errs []error
	seen := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		id, val, _ := strings.Cut(line, "|")
		if val == "" || seen[id] {
			continue
		}
		seen[id] = true
		var st pinState
		if err := json.Unmarshal([]byte(val), &st); err != nil || st.Window == "" {
			// Unreadable: nobody can own it, so just drop the marker.
			if err := run(ctx, "set-option", "-wu", "-t", id, pinOption); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if ownerAlive(st.Owner) {
			continue
		}
		if err := release(ctx, st, run); err != nil {
			errs = append(errs, err)
			continue
		}
		released++
	}
	return released, errors.Join(errs...)
}

// SessionOf returns the id of a session that contains the pane, or ErrNoPane.
func SessionOf(ctx context.Context, t Target, pane string) (string, error) {
	out, err := t.Run(ctx, "list-panes", "-a", "-F", "#{pane_id} #{session_id}")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if id, sess, ok := strings.Cut(line, " "); ok && id == pane {
			return sess, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrNoPane, pane)
}
