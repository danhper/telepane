package tmuxctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// PinOption is the window option that records a pin, so that a daemon that
// died without unpinning can be cleaned up after.
const PinOption = "@telepane_pin"

// Runner runs one tmux invocation (which may hold several commands separated
// by ";" arguments) and returns its standard output. Target is a Runner; tests
// substitute slow or failing ones.
//
// Pinning goes through one-shot commands and never through a control client:
// a window must still be put back after the control client of a session is
// gone (detached from the host, its session destroyed, killed by a service
// manager).
type Runner interface {
	Run(ctx context.Context, args ...string) (string, error)
}

// PinState is what is needed to put a window back as it was. It is stored as
// JSON in the window option.
type PinState struct {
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

// ParsePinState reads the value of the pin option. ok is false when it is
// unreadable.
func ParsePinState(raw string) (st PinState, ok bool) {
	if err := json.Unmarshal([]byte(raw), &st); err != nil || st.Window == "" {
		return PinState{}, false
	}
	return st, true
}

// Window is the part of a window's state that pinning looks at, read through
// one of its panes.
type Window struct {
	ID, Layout string
	Zoomed     bool
	Panes      int
	Active     string
	// Size is the window's own window-size option, empty when unset.
	Size string
	// Saved is the current value of the pin option, empty when unset.
	Saved string
}

// ReadWindow reads the window that contains pane.
func ReadWindow(ctx context.Context, r Runner, pane string) (*Window, error) {
	// Each command's output is tagged so the replies cannot be confused; the
	// option values come from formats so that unset reads as empty.
	out, err := r.Run(ctx, cmdList(
		[]string{"display-message", "-p", "-t", pane,
			"I|#{pane_id}|#{window_id}|#{window_zoomed_flag}|#{window_panes}|#{window_layout}"},
		[]string{"list-panes", "-t", pane, "-F", "A|#{pane_active}|#{pane_id}"},
		[]string{"show-options", "-wqv", "-t", pane, "window-size"},
		[]string{"display-message", "-p", "-t", pane, "S|#{" + PinOption + "}"},
	)...)
	if err != nil {
		return nil, paneError(pane, err)
	}
	w := &Window{}
	found := false
	for line := range strings.SplitSeq(out, "\n") {
		switch {
		case strings.HasPrefix(line, "I|"):
			f := strings.SplitN(line, "|", 6)
			if len(f) != 6 || f[1] != pane {
				return nil, fmt.Errorf("%w: %s", ErrNoPane, pane)
			}
			found = true
			w.ID, w.Zoomed, w.Layout = f[2], f[3] == "1", f[5]
			w.Panes, _ = strconv.Atoi(f[4])
		case strings.HasPrefix(line, "A|1|"):
			w.Active = strings.TrimPrefix(line, "A|1|")
		case strings.HasPrefix(line, "A|"):
		case strings.HasPrefix(line, "S|"):
			w.Saved = strings.TrimPrefix(line, "S|")
		case line != "":
			w.Size = line
		}
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrNoPane, pane)
	}
	return w, nil
}

// State is what a pin of this window must save: the window as it is, unless
// it carries a pin already (left by an earlier daemon, or by this one when a
// restore failed), whose saved state is the one from before any pin.
func (w *Window) State(owner string) PinState {
	if old, ok := ParsePinState(w.Saved); ok && old.Window == w.ID {
		old.Owner = owner
		return old
	}
	return PinState{
		Owner: owner, Window: w.ID, Layout: w.Layout,
		WasZoomed: w.Zoomed, Active: w.Active, WindowSize: w.Size,
	}
}

// ApplyPin makes pane exactly cols x rows: it records st in the pin option,
// zooms the pane when its window w has other panes, then resizes the window.
// All of it is one tmux invocation, so that if it runs late (after a timeout)
// the window is still marked and the marker leads back to the saved state.
func ApplyPin(ctx context.Context, r Runner, w *Window, st PinState, pane string, cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("tmuxctl: cannot pin to %dx%d", cols, rows)
	}
	st.Pane = pane
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	cmds := [][]string{{"set-option", "-w", "-t", w.ID, PinOption, string(b)}}
	if w.Panes > 1 {
		switch {
		case !w.Zoomed:
			cmds = append(cmds, []string{"resize-pane", "-Z", "-t", pane})
		case w.Active != pane:
			// Zoomed on another pane: move the zoom without unzooming.
			cmds = append(cmds, []string{"select-pane", "-Z", "-t", pane})
		}
	}
	cmds = append(cmds, []string{"resize-window", "-t", w.ID, "-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows)})
	if _, err := r.Run(ctx, cmdList(cmds...)...); err != nil {
		return paneError(pane, err)
	}
	return nil
}

// ReleasePin restores automatic sizing, the zoom state and the saved layout,
// and removes the option. It is one tmux invocation, so that a pin command
// running late cannot land in the middle of it. The steps after the first are
// best effort: each runs inside if-shell, whose failure does not stop the
// rest (the layout may no longer fit, a pane may be gone). Whether the window
// is released is then read back: it is when the option is gone, or the
// window is.
func ReleasePin(ctx context.Context, r Runner, st PinState) error {
	w := st.Window
	try := func(name string, args ...string) []string {
		return []string{"if-shell", "-F", "1", cmdLine(name, args...)}
	}
	var cmds [][]string
	if st.WindowSize != "" {
		cmds = append(cmds, []string{"set-option", "-w", "-t", w, "window-size", st.WindowSize})
	} else {
		cmds = append(cmds, []string{"set-option", "-wu", "-t", w, "window-size"})
	}
	cmds = append(cmds, []string{"if-shell", "-F", "-t", w, "#{window_zoomed_flag}", cmdLine("resize-pane", "-Z", "-t", w)})
	if st.Layout != "" {
		cmds = append(cmds, try("select-layout", "-t", w, st.Layout))
	}
	if st.Active != "" {
		cmds = append(cmds, try("select-pane", "-t", st.Active))
		if st.WasZoomed {
			cmds = append(cmds, try("resize-pane", "-Z", "-t", st.Active))
		}
	}
	cmds = append(cmds, []string{"set-option", "-wu", "-t", w, PinOption})
	_, runErr := r.Run(ctx, cmdList(cmds...)...)
	if runErr == nil {
		return nil
	}
	out, err := r.Run(ctx, "list-windows", "-a", "-F", "#{window_id}|#{"+PinOption+"}")
	if err != nil {
		return errors.Join(runErr, err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		if id, val, _ := strings.Cut(line, "|"); id == w && val != "" {
			return runErr
		}
	}
	return nil
}

// Client is a tmux client as the host's tmux lists it.
type Client struct {
	Control  bool
	Activity int64 // unix seconds of its last key
	Session  string
	// Window is the window the client is currently viewing.
	Window string
}

// HostState is what the pin janitor looks at, read in one invocation.
type HostState struct {
	// PaneWindow maps every pane to its window.
	PaneWindow map[string]string
	// WindowSessions lists the sessions each window is linked into.
	WindowSessions map[string][]string
	// WindowPanes is how many panes each window currently holds.
	WindowPanes map[string]int
	// WindowZoomed reports whether each window is currently zoomed.
	WindowZoomed map[string]bool
	Clients      []Client
	// Pins maps windows that carry the pin option to its raw value.
	Pins map[string]string
}

// ReadHostState lists panes, clients and pin options.
func ReadHostState(ctx context.Context, r Runner) (*HostState, error) {
	out, err := r.Run(ctx, cmdList(
		[]string{"list-panes", "-a", "-F", "P|#{pane_id}|#{window_id}|#{session_id}"},
		[]string{"list-clients", "-F", "C|#{client_control_mode}|#{client_activity}|#{session_id}|#{window_id}"},
		[]string{"list-windows", "-a", "-F", "W|#{window_id}|#{window_zoomed_flag}|#{" + PinOption + "}"},
	)...)
	if err != nil {
		return nil, err
	}
	h := &HostState{
		PaneWindow:     map[string]string{},
		WindowSessions: map[string][]string{},
		WindowPanes:    map[string]int{},
		WindowZoomed:   map[string]bool{},
		Pins:           map[string]string{},
	}
	seenPane := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		kind, rest, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		switch kind {
		case "P":
			f := strings.SplitN(rest, "|", 3)
			if len(f) != 3 {
				continue
			}
			paneID, winID, sessID := f[0], f[1], f[2]
			h.PaneWindow[paneID] = winID
			if !seenPane[paneID] {
				seenPane[paneID] = true
				h.WindowPanes[winID]++
			}
			if ss := h.WindowSessions[winID]; len(ss) == 0 || ss[len(ss)-1] != sessID {
				h.WindowSessions[winID] = append(ss, sessID)
			}
		case "C":
			f := strings.SplitN(rest, "|", 4)
			if len(f) < 3 {
				continue
			}
			at, _ := strconv.ParseInt(f[1], 10, 64)
			var win string
			if len(f) == 4 {
				win = f[3]
			}
			h.Clients = append(h.Clients, Client{Control: f[0] == "1", Activity: at, Session: f[2], Window: win})
		case "W":
			f := strings.SplitN(rest, "|", 3)
			if len(f) < 2 {
				continue
			}
			winID := f[0]
			if f[1] == "1" {
				h.WindowZoomed[winID] = true
			}
			if len(f) == 3 && f[2] != "" {
				h.Pins[winID] = f[2]
			}
		}
	}
	return h, nil
}

// DeskActivity is the latest key time of a regular client attached to any
// session the window is linked into and viewing that window, or 0.
func (h *HostState) DeskActivity(window string) int64 {
	var at int64
	for _, sess := range h.WindowSessions[window] {
		for _, c := range h.Clients {
			if !c.Control && c.Session == sess && (c.Window == "" || c.Window == window) && c.Activity > at {
				at = c.Activity
			}
		}
	}
	return at
}

// cmdList joins commands into one argument list for a one-shot invocation.
func cmdList(cmds ...[]string) []string {
	var out []string
	for i, c := range cmds {
		if i > 0 {
			out = append(out, ";")
		}
		out = append(out, c...)
	}
	return out
}

// SweepPins releases every window whose @telepane_pin owner is not alive. It
// is meant for daemon start and uses one-shot commands, not a control client.
func SweepPins(ctx context.Context, t Target, ownerAlive func(owner string) bool) (released int, err error) {
	out, err := t.Run(ctx, "list-windows", "-a", "-F", "#{window_id}|#{"+PinOption+"}")
	if err != nil {
		if !t.Running(ctx) {
			return 0, nil
		}
		return 0, err
	}
	var errs []error
	seen := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		id, val, _ := strings.Cut(line, "|")
		if val == "" || seen[id] {
			continue
		}
		seen[id] = true
		st, ok := ParsePinState(val)
		if !ok {
			// Unreadable: nobody can own it, so just drop the marker.
			if _, err := t.Run(ctx, "set-option", "-wu", "-t", id, PinOption); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if ownerAlive(st.Owner) {
			continue
		}
		if err := ReleasePin(ctx, t, st); err != nil {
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
