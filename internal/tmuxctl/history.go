package tmuxctl

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// MaxHistoryRows is the most rows one History call may ask for. A row costs
// the tmux server's single thread about as much as a row of a screen capture,
// so this bounds how long one call holds up every pane on the host.
const MaxHistoryRows = 256

// HistoryRows is part of a pane's history at one instant.
type HistoryRows struct {
	// Size is the number of rows in the history, and Limit the size at which
	// tmux drops the oldest tenth of them.
	Size, Limit int
	// Cols and Rows are the pane's size. A change of width reflows the
	// history, so indices only mean the same rows while it stays the same.
	Cols, Rows int
	// Lines holds one row per requested index, in the format of
	// Snapshot.Lines. A row whose index is not below Size is not history and
	// must be ignored.
	Lines [][]byte
}

// historyFormat is read with display-message at the start of a History
// request.
const historyFormat = "#{pane_id}|#{history_size}|#{history_limit}|#{pane_width}|#{pane_height}"

// historyRowCmd is the command that prints the history row at index, counted
// from the oldest row. capture-pane wants the row's distance from the screen,
// which tmux works out from the format when it runs the command.
func historyRowCmd(pane string, index int) string {
	at := "#{e|-:" + strconv.Itoa(index) + ",#{history_size}}"
	return cmdLine("capture-pane", "-p", "-e", "-N", "-t", pane, "-S", at, "-E", at)
}

// History reads the rows of pane's history at the given indices, counted from
// the oldest row, in one consistent request.
//
// capture-pane numbers history rows from the newest one, so a row's number
// changes with every row the pane scrolls. Each row is therefore addressed
// with a format that tmux expands when it runs the command: the request stays
// right however much the pane scrolled since the caller last looked. Only tmux
// dropping old rows, clearing the history or reflowing it moves an index; the
// caller detects that by reading rows it already knows.
func (c *Control) History(ctx context.Context, pane string, indices []int) (*HistoryRows, error) {
	if len(indices) > MaxHistoryRows {
		return nil, fmt.Errorf("tmuxctl: %d history rows asked for, at most %d", len(indices), MaxHistoryRows)
	}
	cmds := make([]string, 0, len(indices)+1)
	cmds = append(cmds, cmdLine("display-message", "-p", "-t", pane, historyFormat))
	for _, i := range indices {
		if i < 0 {
			return nil, fmt.Errorf("tmuxctl: negative history index %d", i)
		}
		cmds = append(cmds, historyRowCmd(pane, i))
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
	f := strings.Split(res[0].Lines[0], "|")
	if len(f) != 5 || f[0] != pane {
		// display-message does not fail for a missing pane.
		return nil, fmt.Errorf("%w: %s", ErrNoPane, pane)
	}
	h := &HistoryRows{Lines: make([][]byte, len(indices))}
	for i, dst := range []*int{&h.Size, &h.Limit, &h.Cols, &h.Rows} {
		n, err := strconv.Atoi(f[i+1])
		if err != nil {
			return nil, fmt.Errorf("tmuxctl: bad number %q in %q", f[i+1], res[0].Lines[0])
		}
		*dst = n
	}
	for i, r := range res[1:] {
		if r.Err != nil {
			return nil, paneError(pane, r.Err)
		}
		h.Lines[i] = fixOverline([]byte(strings.Join(r.Lines, "\n")))
	}
	return h, nil
}
