package tmuxctl

import (
	"context"
	"strings"
)

const (
	// sendChunk is the most bytes in one send-keys command; tmux accepts 4096
	// but a smaller command keeps each request line short.
	sendChunk = 512
	// chunksPerRequest bounds one input request line to about 16 KiB, well
	// below a pipe buffer, so that one request cannot fill tmux's stdin on its
	// own.
	chunksPerRequest = 10
)

const hexDigits = "0123456789abcdef"

// SendBytes writes data to the pane's program exactly as given, with
// `send-keys -H`, in as few requests as the request size bound allows.
//
// Every request first leaves any mode the pane is in (`copy-mode -q` cancels
// copy mode and every other mode, and does nothing when there is none). In a
// mode, send-keys feeds the mode's key table instead of the program: the
// viewer's keys would vanish or run copy-mode commands it cannot see, since a
// frame shows the program's screen. Doing it in the same request as the keys,
// rather than from the mode reported by the last capture, leaves no gap in
// which a mode entered since is missed.
func (c *Control) SendBytes(ctx context.Context, pane string, data []byte) error {
	for len(data) > 0 {
		cmds := []string{cmdLine("copy-mode", "-q", "-t", pane)}
		for len(data) > 0 && len(cmds) <= chunksPerRequest {
			n := min(len(data), sendChunk)
			var b strings.Builder
			b.Grow(20 + 3*n)
			b.WriteString("send-keys -t ")
			b.WriteString(Quote(pane))
			b.WriteString(" -H")
			for _, x := range data[:n] {
				b.WriteByte(' ')
				b.WriteByte(hexDigits[x>>4])
				b.WriteByte(hexDigits[x&15])
			}
			cmds = append(cmds, b.String())
			data = data[n:]
		}
		res, err := c.Run(ctx, cmds...)
		if err != nil {
			return err
		}
		for _, r := range res {
			if r.Err != nil {
				return paneError(pane, r.Err)
			}
		}
	}
	return nil
}
