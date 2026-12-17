package config

import (
	"fmt"
	"strings"
)

// KeyEncodings returns the byte sequences a terminal may send for a key named
// like "ctrl+v", "alt+v" or "ctrl+shift+v": modifiers joined with "+" and a
// letter. They are the legacy encoding when one exists, the CSI u encoding
// (kitty keyboard protocol, also tmux's extended-keys-format csi-u) and
// xterm's modifyOtherKeys encoding, since the viewer's terminal encodes keys
// in the mode the remote program asked for.
func KeyEncodings(name string) ([][]byte, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(name)), "+")
	key := parts[len(parts)-1]
	if len(key) != 1 || key[0] < 'a' || key[0] > 'z' {
		return nil, fmt.Errorf("key %q: the key must be a letter, like ctrl+v", name)
	}
	var shift, alt, ctrl bool
	for _, m := range parts[:len(parts)-1] {
		switch m {
		case "shift":
			shift = true
		case "alt", "meta":
			alt = true
		case "ctrl", "control":
			ctrl = true
		default:
			return nil, fmt.Errorf("key %q: unknown modifier %q", name, m)
		}
	}
	if !ctrl && !alt {
		return nil, fmt.Errorf("key %q: an image paste key needs ctrl or alt, or it could not be typed", name)
	}
	c := key[0]
	mod := 1
	if shift {
		mod++
	}
	if alt {
		mod += 2
	}
	if ctrl {
		mod += 4
	}
	var out [][]byte
	switch {
	case ctrl && !shift:
		legacy := []byte{c & 0x1f}
		if alt {
			legacy = append([]byte{0x1b}, legacy...)
		}
		out = append(out, legacy)
	case alt && !ctrl:
		ch := c
		if shift {
			ch -= 'a' - 'A'
		}
		out = append(out, []byte{0x1b, ch})
	}
	out = append(out,
		fmt.Appendf(nil, "\x1b[%d;%du", c, mod),
		fmt.Appendf(nil, "\x1b[27;%d;%d~", mod, c))
	return out, nil
}
