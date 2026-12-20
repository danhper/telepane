package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/fleet"
	"github.com/danhper/telepane/internal/tmuxctl"
)

// hostChoice is one candidate destination host in the picker.
type hostChoice struct {
	Host      string
	Local     bool
	Connected bool
	Default   bool
}

// hostPickerPrompt configures the header and Enter-key verb of the host picker.
type hostPickerPrompt struct {
	Header string
	Action string
}

// buildHostChoices builds an ordered list of candidate hosts from the fleet
// cache. Any host matching srcHost or srcAddr is excluded. When localHost is
// non-empty and not excluded, it is included first among online hosts. When
// preferred is set and not excluded, it is placed first and marked as the
// default (added if not yet in cached).
func buildHostChoices(srcHost, srcAddr, localHost, preferred string, cached []fleet.HostFile) []hostChoice {
	isExcluded := func(host, addr string) bool {
		if srcHost != "" && strings.EqualFold(host, srcHost) {
			return true
		}
		if srcAddr != "" && addr != "" && addr == srcAddr {
			return true
		}
		return false
	}

	var online, offline []hostChoice
	seen := map[string]bool{}
	add := func(c hostChoice) {
		key := strings.ToLower(c.Host)
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		if c.Connected || c.Local {
			online = append(online, c)
		} else {
			offline = append(offline, c)
		}
	}

	// Include this machine when it is a valid destination (e.g. teleporting a
	// remote pane back home).
	if localHost != "" && !isExcluded(localHost, "") {
		add(hostChoice{Host: localHost, Local: true, Connected: true})
	}
	for _, h := range cached {
		if h.Host == "" || isExcluded(h.Host, h.Addr) {
			continue
		}
		add(hostChoice{Host: h.Host, Connected: h.Connected})
	}

	all := make([]hostChoice, 0, len(online)+len(offline)+1)
	all = append(all, online...)
	all = append(all, offline...)

	// Promote the preferred host (flag or config default) to the top, adding it
	// if it is not in the fleet cache yet.
	if preferred != "" && !isExcluded(preferred, "") {
		idx := -1
		for i, c := range all {
			if strings.EqualFold(c.Host, preferred) {
				idx = i
				break
			}
		}
		var top hostChoice
		if idx >= 0 {
			top = all[idx]
			all = append(all[:idx], all[idx+1:]...)
		} else {
			top = hostChoice{Host: preferred, Connected: true}
		}
		top.Default = true
		return append([]hostChoice{top}, all...)
	}

	return all
}

// pickHost puts stdin in raw mode and lets the user select a host from
// choices. ok is false when the user cancels with Esc or Ctrl-C.
func pickHost(in io.Reader, out io.Writer, prompt hostPickerPrompt, choices []hostChoice) (host string, ok bool, err error) {
	f, isFile := in.(*os.File)
	if !isFile || !term.IsTerminal(int(f.Fd())) {
		return "", false, errors.New("--pick needs an interactive terminal: stdin is not a terminal")
	}
	fd := int(f.Fd())
	width, height, err := term.GetSize(fd)
	if err != nil || width <= 0 || height <= 0 {
		width, height = 60, 14
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return "", false, fmt.Errorf("enable raw terminal: %w", err)
	}
	// Use the alternate screen so the picker does not pollute the pane's
	// scrollback when run directly in a shell.
	_, _ = io.WriteString(out, "\x1b[?1049h")
	defer func() {
		_, _ = io.WriteString(out, "\x1b[?25h\x1b[?1049l")
		_ = term.Restore(fd, oldState)
	}()
	return runHostPicker(f, out, prompt, choices, width, height)
}

// runHostPicker is the terminal-independent event loop of pickHost.
func runHostPicker(in io.Reader, out io.Writer, prompt hostPickerPrompt, choices []hostChoice, width, height int) (string, bool, error) {
	var query []rune
	selected := 0

	filtered := func() []hostChoice {
		if len(query) == 0 {
			return choices
		}
		q := strings.ToLower(string(query))
		var out []hostChoice
		for _, c := range choices {
			if strings.Contains(strings.ToLower(c.Host), q) {
				out = append(out, c)
			}
		}
		return out
	}

	action := prompt.Action
	if action == "" {
		action = "select"
	}

	render := func(list []hostChoice) {
		if selected >= len(list) {
			selected = max(0, len(list)-1)
		}
		var b bytes.Buffer
		// Home, clear screen, hide cursor while repainting.
		b.WriteString("\x1b[?25l\x1b[H\x1b[2J")
		fmt.Fprintf(&b, "\x1b[1m%s\x1b[0m\r\n", prompt.Header)
		qStr := string(query)
		fmt.Fprintf(&b, "> %s\r\n\r\n", qStr)

		// Reserve 3 header rows + 2 footer rows.
		maxVisible := max(1, height-5)
		start := 0
		if selected >= maxVisible {
			start = selected - maxVisible + 1
		}
		end := min(len(list), start+maxVisible)

		if len(list) == 0 {
			b.WriteString("  \x1b[2m(no matching hosts)\x1b[0m\r\n")
		} else {
			maxName := 0
			for _, c := range list[start:end] {
				if n := len(c.Host); n > maxName {
					maxName = n
				}
			}
			for i := start; i < end; i++ {
				c := list[i]
				tag := hostChoiceTag(c)
				pad := strings.Repeat(" ", maxName-len(c.Host)+2)
				if i == selected {
					if tag != "" {
						fmt.Fprintf(&b, "\x1b[1;36m>\x1b[0m \x1b[1m%s\x1b[0m%s\x1b[2m%s\x1b[0m\r\n", c.Host, pad, tag)
					} else {
						fmt.Fprintf(&b, "\x1b[1;36m>\x1b[0m \x1b[1m%s\x1b[0m\r\n", c.Host)
					}
				} else {
					if tag != "" {
						fmt.Fprintf(&b, "  %s%s\x1b[2m%s\x1b[0m\r\n", c.Host, pad, tag)
					} else {
						fmt.Fprintf(&b, "  %s\r\n", c.Host)
					}
				}
			}
		}

		footer := fmt.Sprintf("Enter: %s · Up/Down: move · type to filter · Esc: cancel", action)
		if width > 0 && utf8.RuneCountInString(footer) > width {
			footer = fmt.Sprintf("Enter: %s · Up/Down · Esc: cancel", action)
		}
		fmt.Fprintf(&b, "\r\n\x1b[2m%s\x1b[0m", footer)
		// Place cursor at the end of the filter prompt (row 2, col 3+len).
		fmt.Fprintf(&b, "\x1b[2;%dH\x1b[?25h", 3+utf8.RuneCountInString(qStr))
		_, _ = out.Write(b.Bytes())
	}

	render(filtered())

	buf := make([]byte, 64)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			data := buf[:n]
			for len(data) > 0 {
				list := filtered()
				switch {
				case data[0] == '\r' || data[0] == '\n':
					if len(list) > 0 {
						if selected >= len(list) {
							selected = len(list) - 1
						}
						return list[selected].Host, true, nil
					}
					data = data[1:]
				case data[0] == 0x03: // Ctrl-C
					return "", false, nil
				case data[0] == 0x1b:
					if len(data) == 1 {
						return "", false, nil
					}
					act, consumed := parseEscapeSeq(data)
					data = data[consumed:]
					switch act {
					case pickUp:
						if selected > 0 {
							selected--
						}
					case pickDown:
						if selected+1 < len(list) {
							selected++
						}
					}
				case data[0] == 0x10: // Ctrl-P
					if selected > 0 {
						selected--
					}
					data = data[1:]
				case data[0] == 0x0e || data[0] == '\t': // Ctrl-N / Tab
					if selected+1 < len(list) {
						selected++
					}
					data = data[1:]
				case data[0] == 0x7f || data[0] == 0x08: // Backspace
					if len(query) > 0 {
						query = query[:len(query)-1]
						selected = 0
					}
					data = data[1:]
				case data[0] == 0x15: // Ctrl-U
					query = query[:0]
					selected = 0
					data = data[1:]
				default:
					r, sz := utf8.DecodeRune(data)
					data = data[sz:]
					if r >= 0x20 && r != 0x7f && r != utf8.RuneError {
						query = append(query, r)
						selected = 0
					}
				}
			}
			render(filtered())
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", false, nil
			}
			return "", false, err
		}
	}
}

type pickAction int

const (
	pickNone pickAction = iota
	pickUp
	pickDown
)

// parseEscapeSeq decodes one escape sequence starting with ESC (len(b) >= 2)
// and returns the action and how many bytes were consumed.
func parseEscapeSeq(b []byte) (pickAction, int) {
	if len(b) < 2 {
		return pickNone, len(b)
	}
	switch b[1] {
	case '[':
		// CSI sequence: ESC [ <params/intermediates> <final byte 0x40..0x7e>.
		for i := 2; i < len(b); i++ {
			if b[i] >= 0x40 && b[i] <= 0x7e {
				seq := string(b[2 : i+1])
				switch seq {
				case "A", "Z":
					return pickUp, i + 1
				case "B":
					return pickDown, i + 1
				}
				return pickNone, i + 1
			}
		}
		return pickNone, len(b)
	case 'O':
		// SS3 sequence (application cursor keys): ESC O A / ESC O B.
		if len(b) >= 3 {
			switch b[2] {
			case 'A':
				return pickUp, 3
			case 'B':
				return pickDown, 3
			}
			return pickNone, 3
		}
		return pickNone, len(b)
	}
	return pickNone, 2
}

func hostChoiceTag(c hostChoice) string {
	var parts []string
	if c.Default {
		parts = append(parts, "default")
	}
	switch {
	case c.Local:
		parts = append(parts, "this machine")
	case c.Connected:
		parts = append(parts, "connected")
	default:
		parts = append(parts, "offline")
	}
	return strings.Join(parts, " · ")
}

// launchTmuxPopup opens a tmux popup on client running argv. Using
// `run-shell -b -C` returns immediately so invoking `--popup` from a
// keybinding or directly inside a pane never blocks the pane's foreground.
func launchTmuxPopup(ctx context.Context, local *localTmux, client, title string, argv []string) error {
	popupArgs := []string{"display-popup", "-c", client, "-EE", "-k", "-T", title, "-w", "60", "-h", "14"}
	for _, k := range []string{config.EnvConfig, config.EnvRuntimeDir, tmuxctl.RequireSocketEnv} {
		if v, exists := os.LookupEnv(k); exists {
			popupArgs = append(popupArgs, "-e", k+"="+v)
		}
	}
	popupArgs = append(popupArgs, "--")
	popupArgs = append(popupArgs, argv...)

	// run-shell expands formats (#...) before executing -C, so double every '#'.
	var cmdLine strings.Builder
	for i, a := range popupArgs {
		if i > 0 {
			cmdLine.WriteByte(' ')
		}
		if i == 0 {
			cmdLine.WriteString(a)
		} else {
			cmdLine.WriteString(strings.ReplaceAll(tmuxctl.Quote(a), "#", "##"))
		}
	}
	_, err := local.target.Run(ctx, "run-shell", "-b", "-C", cmdLine.String())
	return err
}

func findPopupClient(ctx context.Context, local *localTmux, target string) (client, pane string, err error) {
	session := ""
	if target != "" && !strings.Contains(target, ":") {
		if out, err := local.target.Run(ctx, "display-message", "-p", "-t", target, "#{session_id}"); err == nil && strings.HasPrefix(out, "$") {
			session = out
		}
	}
	if session == "" {
		session = local.resolveSession(ctx)
	}
	if session != "" {
		if client, pane, err = local.invokingClientPane(ctx, session); err == nil && client != "" {
			return client, pane, nil
		}
	}
	return local.invokingClientPane(ctx, "")
}

func telepaneExecutable() (string, error) {
	if viewerExecutable != "" {
		return viewerExecutable, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("find the telepane binary: %w", err)
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}
