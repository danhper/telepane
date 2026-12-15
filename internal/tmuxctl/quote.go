package tmuxctl

import (
	"fmt"
	"strings"
)

// Quote quotes one argument for a tmux command line so that tmux's parser hands
// it to the command unchanged. The result is always wrapped in double quotes:
// inside them only backslash, double quote, dollar sign (environment
// expansion) and a leading tilde (home expansion, which tmux does even in
// quotes) are special, so those get a backslash, and control characters are
// written as octal escapes so the request stays on one line. NUL cannot be
// expressed in a tmux command and is dropped.
func Quote(arg string) string {
	var b strings.Builder
	b.Grow(len(arg) + 2)
	b.WriteByte('"')
	for i := range len(arg) {
		c := arg[i]
		switch {
		case c == 0:
		case c == '\\' || c == '"' || c == '$' || c == '~':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// cmdLine builds one command for a control-mode request: the command name as
// is, every argument quoted.
func cmdLine(name string, args ...string) string {
	var b strings.Builder
	b.WriteString(name)
	for _, a := range args {
		b.WriteByte(' ')
		b.WriteString(Quote(a))
	}
	return b.String()
}
