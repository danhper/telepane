package tmuxctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/danhper/telepane/internal/wire"
)

// ErrNoPane is returned (wrapped) when a pane does not exist.
var ErrNoPane = errors.New("tmuxctl: no such pane")

// Snapshot is the state of one pane at one instant.
type Snapshot struct {
	Cols, Rows int
	// Lines has exactly Rows entries. Each row is captured on its own, so it
	// starts from default attributes; cells past the last used one are absent.
	Lines  [][]byte
	Cursor wire.Cursor
	Modes  wire.Modes
	Title  string
	// Sync reports that the program is mid-redraw (synchronized output); the
	// caller should capture again later.
	Sync        bool
	Dead        bool
	WindowID    string
	SessionID   string
	Zoomed      bool
	WindowPanes int
	// HistorySize is the number of rows in the pane's history, and
	// HistoryLimit the size at which tmux drops the oldest tenth of them.
	HistorySize  int
	HistoryLimit int
	// Probe is the history row at ProbeIndex, counted from the oldest row,
	// when CaptureProbe asked for one and the history is that long; else
	// ProbeIndex is -1.
	Probe      []byte
	ProbeIndex int
}

// captureFormat is read with display-message. The title goes last because it
// can contain the separator.
var captureFormat = strings.Join([]string{
	"#{pane_id}", "#{pane_width}", "#{pane_height}",
	"#{cursor_x}", "#{cursor_y}", "#{cursor_flag}", "#{cursor_shape}", "#{cursor_blinking}",
	"#{pane_key_mode}", "#{keypad_flag}", "#{alternate_on}", "#{synchronized_output_flag}",
	"#{pane_dead}", "#{window_id}", "#{session_id}", "#{window_zoomed_flag}",
	"#{window_panes}", "#{history_size}", "#{history_limit}", "#{pane_private_modes}", "#{pane_title}",
}, "|")

const captureFields = 21

// publicModes are the private modes a viewer mirrors; the rest are handled by
// other fields or irrelevant to it.
var publicModes = []int{1, 1000, 1002, 1003, 1004, 1005, 1006, 2004, 2031}

// Capture reads the visible state of pane in one consistent request.
func (c *Control) Capture(ctx context.Context, pane string) (*Snapshot, error) {
	return c.CaptureProbe(ctx, pane, -1)
}

// CaptureProbe is Capture that also reads, in the same request, the history
// row at index probe, counted from the oldest row (see History). The caller
// compares it with what it read there before: the size of the history alone
// does not tell whether its rows moved, because a full history returns to
// the same size every time tmux drops old rows and as many new ones arrive.
// A negative probe reads none.
func (c *Control) CaptureProbe(ctx context.Context, pane string, probe int) (*Snapshot, error) {
	c.mu.Lock()
	rows := c.heights[pane]
	c.mu.Unlock()

	// A pane that is resized between requests needs one retry with the right
	// row count; more than a few means it is being resized continuously.
	for range 4 {
		snap, err := c.captureRows(ctx, pane, rows, probe)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.heights[pane] = snap.Rows
		c.mu.Unlock()
		if snap.Rows == rows {
			return snap, nil
		}
		rows = snap.Rows
	}
	return nil, fmt.Errorf("tmuxctl: pane %s kept changing size during capture", pane)
}

// captureRows sends one request for rows rows. The returned snapshot has
// Lines only if the pane really has that many rows.
func (c *Control) captureRows(ctx context.Context, pane string, rows, probe int) (*Snapshot, error) {
	cmds := make([]string, 0, rows+2)
	cmds = append(cmds, cmdLine("display-message", "-p", "-t", pane, captureFormat))
	for y := range rows {
		cmds = append(cmds, cmdLine("capture-pane", "-p", "-e", "-N", "-t", pane,
			"-S", strconv.Itoa(y), "-E", strconv.Itoa(y)))
	}
	if probe >= 0 {
		cmds = append(cmds, historyRowCmd(pane, probe))
	}
	res, err := c.Run(ctx, cmds...)
	if err != nil {
		return nil, err
	}
	if res[0].Err != nil {
		return nil, paneError(pane, res[0].Err)
	}
	if len(res[0].Lines) != 1 {
		return nil, fmt.Errorf("tmuxctl: unexpected display-message reply %q", res[0].Lines)
	}
	if !strings.HasPrefix(res[0].Lines[0], pane+"|") {
		// display-message does not fail for a missing pane: it expands the
		// format with empty values (or for another pane).
		return nil, fmt.Errorf("%w: %s", ErrNoPane, pane)
	}
	snap, err := parseSnapshot(res[0].Lines[0])
	if err != nil {
		return nil, err
	}
	snap.ProbeIndex = -1
	if snap.Rows != rows {
		return &snap.Snapshot, nil
	}
	snap.Lines = make([][]byte, rows)
	for y, r := range res[1 : rows+1] {
		if r.Err != nil {
			return nil, paneError(pane, r.Err)
		}
		snap.Lines[y] = fixOverline([]byte(strings.Join(r.Lines, "\n")))
	}
	if probe >= 0 && probe < snap.HistorySize {
		r := res[rows+1]
		if r.Err != nil {
			return nil, paneError(pane, r.Err)
		}
		snap.Probe = fixOverline([]byte(strings.Join(r.Lines, "\n")))
		snap.ProbeIndex = probe
	}
	return &snap.Snapshot, nil
}

// fixOverline repairs a tmux bug in capture-pane -e. tmux prints two-digit
// attribute codes as "d:d", which is right for the underline styles (4:2 to
// 4:5) but turns overline, code 53, into "5:3". A terminal reads that as blink.
// Seen in tmux 3.8a (grid_string_cells_code). Only SGR parameters are touched,
// so text such as "15:30" is left alone.
func fixOverline(row []byte) []byte {
	if !bytes.Contains(row, []byte("5:3")) {
		return row
	}
	out := make([]byte, 0, len(row))
	for i := 0; i < len(row); {
		if row[i] != 0x1b || i+1 >= len(row) || row[i+1] != '[' {
			out = append(out, row[i])
			i++
			continue
		}
		// A CSI sequence: parameter and intermediate bytes, then a final byte.
		end := i + 2
		for end < len(row) && row[end] >= 0x20 && row[end] <= 0x3f {
			end++
		}
		if end >= len(row) || row[end] != 'm' {
			out = append(out, row[i])
			i++
			continue
		}
		out = append(out, 0x1b, '[')
		for n, param := range bytes.Split(row[i+2:end], []byte{';'}) {
			if n > 0 {
				out = append(out, ';')
			}
			if string(param) == "5:3" {
				out = append(out, "53"...)
			} else {
				out = append(out, param...)
			}
		}
		out = append(out, 'm')
		i = end + 1
	}
	return out
}

func paneError(pane string, err error) error {
	if strings.Contains(err.Error(), "can't find pane") {
		return fmt.Errorf("%w: %s", ErrNoPane, pane)
	}
	return err
}

type parsedSnapshot struct {
	Snapshot
	PaneID string
}

func parseSnapshot(s string) (*parsedSnapshot, error) {
	f := strings.SplitN(s, "|", captureFields)
	if len(f) != captureFields {
		return nil, fmt.Errorf("tmuxctl: unexpected pane format reply %q", s)
	}
	var perr error
	num := func(v string) int {
		n, err := strconv.Atoi(v)
		if err != nil && perr == nil {
			perr = fmt.Errorf("tmuxctl: bad number %q in %q", v, s)
		}
		return n
	}
	p := &parsedSnapshot{PaneID: f[0]}
	sn := &p.Snapshot
	sn.Cols, sn.Rows = num(f[1]), num(f[2])
	sn.Cursor.X, sn.Cursor.Y = num(f[3]), num(f[4])
	sn.Cursor.Visible = f[5] == "1"
	switch f[6] {
	case "block":
		sn.Cursor.Shape = wire.CursorBlock
	case "underline":
		sn.Cursor.Shape = wire.CursorUnderline
	case "bar":
		sn.Cursor.Shape = wire.CursorBar
	default:
		sn.Cursor.Shape = wire.CursorDefault
	}
	sn.Cursor.Blink = f[7] == "1"
	switch f[8] {
	case "Ext 1":
		sn.Modes.KeyMode = wire.KeyModeExt1
	case "Ext 2":
		sn.Modes.KeyMode = wire.KeyModeExt2
	default:
		sn.Modes.KeyMode = wire.KeyModeLegacy
	}
	sn.Modes.Keypad = f[9] == "1"
	sn.Modes.Alt = f[10] == "1"
	sn.Sync = f[11] == "1"
	sn.Dead = f[12] == "1"
	sn.WindowID, sn.SessionID = f[13], f[14]
	sn.Zoomed = f[15] == "1"
	sn.WindowPanes = num(f[16])
	sn.HistorySize = num(f[17])
	sn.HistoryLimit = num(f[18])
	for _, m := range strings.Split(f[19], ",") {
		if m == "" {
			continue
		}
		n := num(m)
		if n == 2026 {
			sn.Sync = true
		}
		if slices.Contains(publicModes, n) {
			sn.Modes.Private = append(sn.Modes.Private, n)
		}
	}
	slices.Sort(sn.Modes.Private)
	sn.Title = f[20]
	if perr != nil {
		return nil, perr
	}
	return p, nil
}
