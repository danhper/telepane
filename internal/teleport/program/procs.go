// Package program works out what runs in the foreground of a tmux pane and
// finds coding agent sessions (Claude Code, Codex, Antigravity), so a pane can
// be recreated elsewhere.
package program

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Proc is one row of ps output.
type Proc struct {
	PID, PPID, PGID, TPGID int
	// Args is the command line as ps prints it.
	Args string
}

// Argv preserves argument boundaries (notably in codex resume -C DIR ID).
// ps flattens the arguments into a single string on both Linux and macOS.
func (p Proc) Argv() []string {
	if args := processArgs(p.PID); len(args) != 0 {
		return args
	}
	return strings.Fields(p.Args)
}

var ttyRe = regexp.MustCompile(`^/dev/[A-Za-z0-9/]+$`)

// List returns the processes whose controlling terminal is tty (as tmux's
// #{pane_tty} gives it, e.g. /dev/pts/3 or /dev/ttys004).
func List(ctx context.Context, tty string) ([]Proc, error) {
	if !ttyRe.MatchString(tty) {
		return nil, fmt.Errorf("invalid tty %q", tty)
	}
	cmd := exec.CommandContext(ctx, "ps", psArgs(tty)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return nil, fmt.Errorf("run ps: %w", err)
		}
		// ps exits non-zero when nothing matches the tty.
		if len(bytes.TrimSpace(out)) == 0 {
			return nil, nil
		}
	}
	return parsePS(string(out))
}

// psArgs is the argument list of the ps invocation. It only uses options that
// procps and BSD ps both accept, so one invocation works on Linux and macOS:
// BSD ps takes everything after the first "=" of an -o argument as the
// column's header, so each column gets its own -o; and -ww stops ps cutting
// args to the terminal width.
func psArgs(tty string) []string {
	return []string{"-ww",
		"-o", "pid=", "-o", "ppid=", "-o", "pgid=", "-o", "tpgid=", "-o", "args=",
		"-t", strings.TrimPrefix(tty, "/dev/")}
}

// parsePS parses the output of the ps invocation used by List.
func parsePS(out string) ([]Proc, error) {
	var procs []Proc
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		rest := line
		var nums [4]int
		for i := range nums {
			rest = strings.TrimLeft(rest, " \t")
			end := strings.IndexAny(rest, " \t")
			if end < 0 {
				if i < 3 || rest == "" {
					return nil, fmt.Errorf("parse ps line %q: too few fields", line)
				}
				end = len(rest)
			}
			n, err := strconv.Atoi(rest[:end])
			if err != nil {
				return nil, fmt.Errorf("parse ps line %q: %w", line, err)
			}
			nums[i] = n
			rest = rest[end:]
		}
		procs = append(procs, Proc{
			PID: nums[0], PPID: nums[1], PGID: nums[2], TPGID: nums[3],
			Args: strings.TrimSpace(rest),
		})
	}
	return procs, nil
}

// Kind is the type of program a pane runs.
type Kind string

// Supported program kinds.
const (
	KindShell  Kind = "shell"
	KindClaude Kind = "claude"
	KindCodex  Kind = "codex"
	KindAgy    Kind = "agy"
)

// IsAgent reports whether k is a supported coding agent rather than a shell.
func (k Kind) IsAgent() bool {
	return k == KindClaude || k == KindCodex || k == KindAgy
}

// Program is what runs in the foreground of a pane.
type Program struct {
	Kind Kind
	// PID is the process that owns the foreground: the shell, or the claude process.
	PID int
	// Name is the base name of its command, without a leading "-".
	Name string
	// RootShell is true when the pane's first process is a shell.
	RootShell bool
	// Others names the other programs on the terminal that would die with the
	// pane: background and suspended jobs. Base names, sorted, without
	// duplicates.
	Others []string
}

// UnsupportedError says that the foreground program is neither a shell nor a
// supported agent.
type UnsupportedError struct{ Name string }

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("the pane is running %q, which telepane cannot move", e.Name)
}

var shellNames = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "fish": true, "dash": true,
	"ksh": true, "mksh": true, "tcsh": true, "csh": true, "nu": true,
	"elvish": true, "xonsh": true,
}

// classify returns the kind and base name of a command line. The kind is ""
// when the program is unsupported.
func classify(args string) (Kind, string) {
	toks := strings.Fields(args)
	if len(toks) == 0 {
		return "", ""
	}
	// Login shells show up as "-zsh".
	name := strings.TrimPrefix(path.Base(toks[0]), "-")
	switch {
	case shellNames[name]:
		return KindShell, name
	case name == "claude":
		return KindClaude, name
	case name == "codex":
		return KindCodex, name
	case name == "antigravity" || name == "agy":
		return KindAgy, "agy"
	case (name == "node" || name == "bun") && len(toks) > 1:
		// npm installs run agents as "node .../claude" or via their package path.
		switch {
		case path.Base(toks[1]) == "claude" || strings.Contains(toks[1], "/@anthropic-ai/claude-code/"):
			return KindClaude, "claude"
		case path.Base(toks[1]) == "codex" || strings.Contains(toks[1], "/@openai/codex/"):
			return KindCodex, "codex"
		}
	}
	return "", name
}

// Detect decides what runs in the foreground. ignorePID, when non-zero, is
// the telepane process typed into the pane itself: it is skipped so the
// program that was running before it is reported.
func Detect(procs []Proc, panePID, ignorePID int) (*Program, error) {
	byPID := make(map[int]Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	tpgid := 0
	if p, ok := byPID[panePID]; ok {
		tpgid = p.TPGID
	} else {
		for _, p := range procs {
			if p.TPGID > 0 {
				tpgid = p.TPGID
				break
			}
		}
	}
	if tpgid <= 0 {
		return nil, errors.New("cannot determine the foreground process group of the pane")
	}

	owner, ok := byPID[tpgid]
	if !ok {
		// The group leader exited; the oldest survivor stands in for it.
		for _, p := range procs {
			if p.PGID == tpgid && (!ok || p.PID < owner.PID) {
				owner, ok = p, true
			}
		}
		if !ok {
			return nil, fmt.Errorf("no process found in foreground process group %d", tpgid)
		}
	}

	// ignored is the telepane process typed into the pane, once it applies.
	var ignored *Proc
	if ignorePID != 0 {
		if self, in := byPID[ignorePID]; in && firstName(self.Args) == "telepane" {
			ancestors := ancestorsOf(byPID, self)
			// Agents run tools in their own process group, so the group
			// condition is waived when an ancestor is the foreground owner or
			// a supported agent.
			applies := self.PGID == tpgid
			for _, a := range ancestors {
				if k, _ := classify(a.Args); a.PGID == tpgid || k.IsAgent() {
					applies = true
				}
			}
			if applies {
				parent, in := byPID[self.PPID]
				if !in {
					return nil, fmt.Errorf("parent process %d of telepane not found", self.PPID)
				}
				owner = parent
				// An agent further up owns the pane: telepane runs in one of
				// its tools.
				for _, a := range ancestors {
					if k, _ := classify(a.Args); k.IsAgent() {
						owner = a
						break
					}
				}
				ignored = &self
			}
		}
	}

	kind, name := classify(owner.Args)
	if kind == "" {
		return nil, &UnsupportedError{Name: name}
	}
	prog := &Program{Kind: kind, PID: owner.PID, Name: name}
	// The npm shim can own the foreground group while its native child
	// holds the session files. Only follow a direct child of the same
	// agent and group, never a tool started by the agent.
	if launcher := firstName(owner.Args); kind.IsAgent() && (launcher == "node" || launcher == "bun") {
		for _, child := range procs {
			if child.PPID == owner.PID && child.PGID == owner.PGID && firstName(child.Args) == name {
				prog.PID = child.PID
				break
			}
		}
	}
	if root, in := byPID[panePID]; in {
		rk, _ := classify(root.Args)
		prog.RootShell = rk == KindShell
	}

	// A shell below a program that is not a shell (vim's :shell or :!, sudo -s)
	// is not the pane's own shell: moving the pane would kill that program or
	// lose the shell's context.
	if kind == KindShell && owner.PID != panePID {
		for _, a := range ancestorsOf(byPID, owner) {
			if k, n := classify(a.Args); k == "" {
				return nil, &UnsupportedError{Name: n}
			}
			if a.PID == panePID {
				break
			}
		}
	}

	// Everything not excluded here dies with the pane.
	skip := map[int]bool{owner.PID: true}
	for _, a := range ancestorsOf(byPID, owner) {
		skip[a.PID] = true
	}
	if kind.IsAgent() {
		markDescendants(procs, owner.PID, skip)
	}
	if ignored != nil {
		skip[ignored.PID] = true
		for _, p := range procs {
			if p.PGID == ignored.PGID {
				skip[p.PID] = true
			}
		}
		markDescendants(procs, ignored.PID, skip)
	}
	seen := map[string]bool{}
	for _, p := range procs {
		if skip[p.PID] {
			continue
		}
		if _, n := classify(p.Args); n != "" && !seen[n] {
			seen[n] = true
			prog.Others = append(prog.Others, n)
		}
	}
	sort.Strings(prog.Others)
	return prog, nil
}

// Has reports whether any process on the terminal is of kind k.
func Has(procs []Proc, k Kind) bool {
	for _, p := range procs {
		if kind, _ := classify(p.Args); kind == k {
			return true
		}
	}
	return false
}

// ancestorsOf returns the ancestors of p present in byPID, nearest first.
func ancestorsOf(byPID map[int]Proc, p Proc) []Proc {
	var out []Proc
	seen := map[int]bool{p.PID: true}
	for {
		parent, ok := byPID[p.PPID]
		if !ok || seen[parent.PID] {
			return out
		}
		seen[parent.PID] = true
		out = append(out, parent)
		p = parent
	}
}

// markDescendants adds every descendant of pid to set.
func markDescendants(procs []Proc, pid int, set map[int]bool) {
	queue := []int{pid}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, p := range procs {
			if p.PPID == cur && !set[p.PID] {
				set[p.PID] = true
				queue = append(queue, p.PID)
			}
		}
	}
}

// firstName is the base name of the first token of args, without a leading "-".
func firstName(args string) string {
	return strings.TrimPrefix(path.Base(firstToken(args)), "-")
}

func firstToken(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}
