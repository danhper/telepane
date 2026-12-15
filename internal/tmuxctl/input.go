package tmuxctl

import (
	"context"
	"strings"
)

// sendChunk is the most bytes in one send-keys command; tmux accepts 4096 but
// a smaller command keeps each request line short.
const sendChunk = 512

const hexDigits = "0123456789abcdef"

// SendBytes writes data to the pane's program exactly as given, with
// `send-keys -H`. All chunks go out in one request.
func (c *Control) SendBytes(ctx context.Context, pane string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	var cmds []string
	for len(data) > 0 {
		n := min(len(data), sendChunk)
		var b strings.Builder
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
	return nil
}
