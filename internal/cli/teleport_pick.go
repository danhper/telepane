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

// teleportHostChoice is one candidate destination host in the picker.
type teleportHostChoice struct {
	Host      string
	Local     bool
	Connected bool
	Default   bool
}

// teleportHostChoices builds the ordered list of destination hosts for a
// teleport from srcHost/srcAddr. The source host itself is excluded. When
// preferred is set and differs from the source host, it is placed first and
// marked as the default; otherwise, for a remote source pane, localHost is
// placed first so that pressing Enter brings the pane back to this machine.
func teleportHostChoices(srcHost, srcAddr, localHost, preferred string, cached []fleet.HostFile) []teleportHostChoice {
	isSource := func(host, addr string) bool {
		if srcHost != "" && strings.EqualFold(host, srcHost) {
			return true
		}
		if srcAddr != "" && addr != "" && addr == srcAddr {
			return true
		}
		return false
	}

	var online, offline []teleportHostChoice
	seen := map[string]bool{}
	add := func(c teleportHostChoice) {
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

	// Include this machine as a destination when moving a remote pane.
	localIsSource := isSource(localHost, "")
	if !localIsSource && localHost != "" {
		add(teleportHostChoice{Host: localHost, Local: true, Connected: true})
	}
	for _, h := range cached {
		if h.Host == "" || isSource(h.Host, h.Addr) {
			continue
		}
		add(teleportHostChoice{Host: h.Host, Connected: h.Connected})
	}

	all := make([]teleportHostChoice, 0, len(online)+len(offline)+1)
	all = append(all, online...)
	all = append(all, offline...)

	// Promote the preferred host (flag or config default) to the top, adding it
	// if it is not in the fleet cache yet.
	if preferred != "" && !isSource(preferred, "") {
		idx := -1
		for i, c := range all {
			if strings.EqualFold(c.Host, preferred) {
				idx = i
				break
			}
		}
		var top teleportHostChoice
		if idx >= 0 {
			top = all[idx]
			all = append(all[:idx], all[idx+1:]...)
		} else {
			top = teleportHostChoice{Host: preferred, Connected: true}
		}
		top.Default = true
		return append([]teleportHostChoice{top}, all...)
	}

	// With no other default, a remote pane already has localHost first above
	// (online starts with localHost when !localIsSource).
	return all
}

// pickTeleportHost puts stdin in raw mode and lets the user select a host from
// choices. ok is false when the user cancels with Esc or Ctrl-C.
func pickTeleportHost(in io.Reader, out io.Writer, label string, choices []teleportHostChoice) (host string, ok bool, err error) {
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
	return runHostPicker(f, out, label, choices, width, height)
}

// runHostPicker is the terminal-independent event loop of pickTeleportHost.
func runHostPicker(in io.Reader, out io.Writer, label string, choices []teleportHostChoice, width, height int) (string, bool, error) {
	var query []rune
	selected := 0

	filtered := func() []teleportHostChoice {
		if len(query) == 0 {
			return choices
		}
		q := strings.ToLower(string(query))
		var out []teleportHostChoice
		for _, c := range choices {
			if strings.Contains(strings.ToLower(c.Host), q) {
				out = append(out, c)
			}
		}
		return out
	}

	render := func(list []teleportHostChoice) {
		if selected >= len(list) {
			selected = max(0, len(list)-1)
		}
		var b bytes.Buffer
		// Home, clear screen, hide cursor while repainting.
		b.WriteString("\x1b[?25l\x1b[H\x1b[2J")
		fmt.Fprintf(&b, "\x1b[1mTeleport %s to:\x1b[0m\r\n", label)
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

		footer := "Enter: teleport · Up/Down: move · type to filter · Esc: cancel"
		if width > 0 && utf8.RuneCountInString(footer) > width {
			footer = "Enter: teleport · Up/Down · Esc: cancel"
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

func hostChoiceTag(c teleportHostChoice) string {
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

// runTeleportPopup opens a tmux popup on the invoking client running
// `telepane teleport --pick` for target. Using `run-shell -b -C` returns
// immediately so that invoking `--popup` from a keybinding or even directly
// inside the pane being moved never blocks the pane's foreground.
func runTeleportPopup(ctx context.Context, target string, f teleportFlags) error {
	local, ok, err := localTmuxFromEnv()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("--popup requires tmux")
	}

	// Find the invoking client and, when target is omitted, its active pane.
	client, activePane, err := findPopupClient(ctx, local, target)
	if err != nil {
		return err
	}
	if client == "" {
		return errors.New("no attached tmux client for --popup")
	}
	if target == "" {
		if target = os.Getenv("TMUX_PANE"); target == "" {
			target = activePane
		}
	}
	if target == "" {
		return errors.New("cannot determine which pane to teleport: pass TARGET or #{pane_id}")
	}

	exe, err := telepaneExecutable()
	if err != nil {
		return err
	}
	argv := buildPopupCommand(exe, configPath, target, f)

	popupArgs := []string{"display-popup", "-c", client, "-EE", "-k", "-T", " Teleport ", "-w", "60", "-h", "14"}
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
	_, err = local.target.Run(ctx, "run-shell", "-b", "-C", cmdLine.String())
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

func buildPopupCommand(exe, cfgPath, target string, f teleportFlags) []string {
	argv := []string{exe}
	if cfgPath != "" {
		argv = append(argv, "--config", cfgPath)
	}
	argv = append(argv, "teleport", "--pick")
	if f.to != "" {
		argv = append(argv, "--to", f.to)
	}
	if f.addr != "" {
		argv = append(argv, "--addr", f.addr)
	}
	if f.dir != "" {
		argv = append(argv, "--dir", f.dir)
	}
	if f.session != "" {
		argv = append(argv, "--session", f.session)
	}
	if f.keep {
		argv = append(argv, "--keep")
	}
	if f.closeSource {
		argv = append(argv, "--close")
	}
	if f.force {
		argv = append(argv, "--force")
	}
	if f.replaceSession {
		argv = append(argv, "--replace-session")
	}
	if f.noHistory {
		argv = append(argv, "--no-history")
	}
	if f.noOpen {
		argv = append(argv, "--no-open")
	}
	if target != "" {
		argv = append(argv, "--", target)
	}
	return argv
}
