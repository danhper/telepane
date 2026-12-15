package cli

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// now is replaceable in tests.
var now = time.Now

// ago renders how long before now the unix time t was.
func ago(t int64) string {
	if t <= 0 {
		return "never"
	}
	d := now().Sub(time.Unix(t, 0))
	switch {
	case d < 0, d < 2*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// tildePath shortens the home directory prefix of p to "~".
func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == "/" {
		return p
	}
	if p == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, home+"/"); ok {
		return "~/" + rest
	}
	return p
}

// clean makes s safe for one table cell.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}
