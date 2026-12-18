// Package clipboard reads and writes the clipboard of the machine it runs on
// by running the usual command-line tools: osascript and pbcopy on macOS,
// wl-copy and wl-paste on Wayland, xclip or xsel on X11. It also sets the
// buffer of a tmux server. Every command goes through a Runner, so tests
// never touch a real clipboard.
package clipboard

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
)

// ErrUnavailable means this machine has no clipboard the package can reach:
// no tool, or no display for it.
var ErrUnavailable = errors.New("no clipboard available")

// Cmd is one command to run.
type Cmd struct {
	Name string
	Args []string
	// Env is added to the environment of the process.
	Env []string
	// Stdin is fed to the process, unless StdinFile names a file to feed.
	Stdin     []byte
	StdinFile string
	// Detached marks a tool that leaves a child behind to serve the
	// clipboard (xclip, xsel, wl-copy). Its output is discarded, so that no
	// pipe is held open by the child.
	Detached bool
}

func (c Cmd) String() string { return strings.Join(append([]string{c.Name}, c.Args...), " ") }

// Runner runs commands. Exec is the real one.
type Runner interface {
	// Run runs c and returns its standard output.
	Run(ctx context.Context, c Cmd) ([]byte, error)
	// LookPath reports whether the program name is installed.
	LookPath(name string) bool
}

// maxOutput bounds what a command may print: the base64 of the largest
// image, and room.
const maxOutput = 32 << 20

// Exec runs commands as processes.
type Exec struct{}

// Run implements Runner.
func (Exec) Run(ctx context.Context, c Cmd) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	if len(c.Env) > 0 {
		cmd.Env = append(os.Environ(), c.Env...)
	}
	switch {
	case c.StdinFile != "":
		f, err := os.Open(c.StdinFile)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		cmd.Stdin = f
	case c.Stdin != nil:
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	var out, errb limited
	out.max, errb.max = maxOutput, 4096
	if !c.Detached {
		cmd.Stdout, cmd.Stderr = &out, &errb
	}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if out.over {
		return nil, fmt.Errorf("%s: output too large", c.Name)
	}
	if err != nil {
		if msg := strings.TrimSpace(errb.buf.String()); msg != "" {
			return nil, fmt.Errorf("%s: %w: %s", c.Name, err, msg)
		}
		return nil, fmt.Errorf("%s: %w", c.Name, err)
	}
	return out.buf.Bytes(), nil
}

// LookPath implements Runner.
func (Exec) LookPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

type limited struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.max {
		l.over = true
		return 0, io.ErrShortWrite
	}
	return l.buf.Write(p)
}

// System is this machine's clipboard.
type System struct {
	// GOOS selects the tools: "darwin" or anything else for Linux and the
	// like.
	GOOS   string
	Getenv func(string) string
	Glob   func(pattern string) ([]string, error)
	Run    Runner

	mu sync.Mutex
	// count is the macOS pasteboard's change count when Image last looked,
	// and image what it found then.
	count string
	image []byte
}

// OS returns the real clipboard of this machine.
func OS() *System {
	return &System{GOOS: runtime.GOOS, Getenv: os.Getenv, Glob: filepath.Glob, Run: Exec{}}
}

// display says how to reach a Linux clipboard: which tool family, and the
// environment the tool needs.
type display struct {
	wayland bool
	env     []string
}

// textCmd returns the command that copies its standard input, if there is
// one. Only a display named in the environment counts: a viewer without one
// is in an ssh session or a console, where the terminal is the clipboard.
func (s *System) textCmd() (Cmd, bool) {
	if s.GOOS == "darwin" {
		// Force UTF-8 so non-ASCII text is not mangled when LC_CTYPE is C/unset.
		return Cmd{Name: "pbcopy", Env: []string{"LC_CTYPE=UTF-8"}}, s.Run.LookPath("pbcopy")
	}
	if s.Getenv("WAYLAND_DISPLAY") != "" && s.Run.LookPath("wl-copy") {
		return Cmd{Name: "wl-copy", Detached: true}, true
	}
	if s.Getenv("DISPLAY") != "" {
		if s.Run.LookPath("xclip") {
			return Cmd{Name: "xclip", Args: []string{"-selection", "clipboard", "-i"}, Detached: true}, true
		}
		if s.Run.LookPath("xsel") {
			return Cmd{Name: "xsel", Args: []string{"--clipboard", "--input"}, Detached: true}, true
		}
	}
	return Cmd{}, false
}

// CanSetText reports whether SetText has a tool to use.
func (s *System) CanSetText() bool {
	_, ok := s.textCmd()
	return ok
}

// SetText puts text on the clipboard.
func (s *System) SetText(ctx context.Context, text []byte) error {
	c, ok := s.textCmd()
	if !ok {
		return ErrUnavailable
	}
	c.Stdin = text
	_, err := s.Run.Run(ctx, c)
	return err
}

// darwinReadImage prints the pasteboard's change count and, unless it is the
// one given, "png" and the base64 of its image (a TIFF is converted), or
// "none". argv[1] names a private pasteboard instead of the general one; only
// tests by hand use it.
const darwinReadImage = `ObjC.import("AppKit");
function run(argv) {
  var pb = argv[1] ? $.NSPasteboard.pasteboardWithName(argv[1]) : $.NSPasteboard.generalPasteboard;
  var n = pb.changeCount;
  if (String(n) === argv[0]) return n + "\nsame";
  var d = pb.dataForType("public.png");
  if (d.isNil()) {
    var t = pb.dataForType("public.tiff");
    if (t.isNil()) return n + "\nnone";
    var rep = $.NSBitmapImageRep.imageRepWithData(t);
    if (rep.isNil()) return n + "\nnone";
    d = rep.representationUsingTypeProperties($.NSBitmapImageFileTypePNG, $());
    if (d.isNil()) return n + "\nnone";
  }
  return n + "\npng\n" + d.base64EncodedStringWithOptions(0).js;
}`

// darwinWriteImage puts the PNG file argv[0] on the pasteboard.
const darwinWriteImage = `ObjC.import("AppKit");
function run(argv) {
  var pb = argv[1] ? $.NSPasteboard.pasteboardWithName(argv[1]) : $.NSPasteboard.generalPasteboard;
  var d = $.NSData.dataWithContentsOfFile(argv[0]);
  if (d.isNil()) throw new Error("cannot read " + argv[0]);
  pb.clearContents;
  if (!pb.setDataForType(d, "public.png")) throw new Error("the pasteboard refused the image");
  return "";
}`

func jxa(script string, args ...string) Cmd {
	return Cmd{Name: "osascript", Args: append([]string{"-l", "JavaScript", "-e", script}, args...)}
}

// Image returns the PNG image on the clipboard, or nil when it holds none.
func (s *System) Image(ctx context.Context) ([]byte, error) {
	if s.GOOS == "darwin" {
		return s.darwinImage(ctx)
	}
	// As for text, only a display named in the environment counts. Fall back
	// from Wayland to XWayland (DISPLAY + xclip) when wl-paste is missing.
	var list, get Cmd
	switch {
	case s.Getenv("WAYLAND_DISPLAY") != "" && s.Run.LookPath("wl-paste"):
		list = Cmd{Name: "wl-paste", Args: []string{"--list-types"}}
		get = Cmd{Name: "wl-paste", Args: []string{"--no-newline", "--type", "image/png"}}
	case s.Getenv("DISPLAY") != "" && s.Run.LookPath("xclip"):
		list = Cmd{Name: "xclip", Args: []string{"-selection", "clipboard", "-t", "TARGETS", "-o"}}
		get = Cmd{Name: "xclip", Args: []string{"-selection", "clipboard", "-t", "image/png", "-o"}}
	default:
		return nil, ErrUnavailable
	}
	types, err := s.Run.Run(ctx, list)
	if err != nil {
		// An empty clipboard makes both tools fail.
		return nil, nil
	}
	if !slices.Contains(strings.Fields(string(types)), "image/png") {
		return nil, nil
	}
	return s.Run.Run(ctx, get)
}

func (s *System) darwinImage(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	known := s.count
	s.mu.Unlock()
	out, err := s.Run.Run(ctx, jxa(darwinReadImage, known))
	if err != nil {
		return nil, err
	}
	count, rest, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	kind, data, _ := strings.Cut(rest, "\n")
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "same":
		if count == s.count {
			return s.image, nil
		}
		return nil, fmt.Errorf("osascript: change count %s, expected %s", count, s.count)
	case "none":
		s.count, s.image = count, nil
		return nil, nil
	case "png":
		img, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, fmt.Errorf("osascript: image is not base64: %w", err)
		}
		s.count, s.image = count, img
		return img, nil
	}
	return nil, fmt.Errorf("osascript: unexpected output %.40q", out)
}

// SetImage puts the PNG file at path on the clipboard.
func (s *System) SetImage(ctx context.Context, path string) error {
	if s.GOOS == "darwin" {
		_, err := s.Run.Run(ctx, jxa(darwinWriteImage, path))
		return err
	}
	if d, ok := s.waylandDisplay(); ok && s.Run.LookPath("wl-copy") {
		_, err := s.Run.Run(ctx, Cmd{Name: "wl-copy", Args: []string{"--type", "image/png"}, Env: d.env, StdinFile: path, Detached: true})
		return err
	}
	if d, ok := s.x11Display(); ok && s.Run.LookPath("xclip") {
		_, err := s.Run.Run(ctx, Cmd{Name: "xclip", Args: []string{"-selection", "clipboard", "-t", "image/png", "-i", path}, Env: d.env, Detached: true})
		return err
	}
	return ErrUnavailable
}

func (s *System) waylandDisplay() (display, bool) {
	if s.Getenv("WAYLAND_DISPLAY") != "" {
		return display{wayland: true}, true
	}
	if rt := s.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		matches, _ := s.Glob(filepath.Join(rt, "wayland-[0-9]*"))
		for _, m := range matches {
			if !strings.HasSuffix(m, ".lock") {
				return display{wayland: true, env: []string{"WAYLAND_DISPLAY=" + filepath.Base(m)}}, true
			}
		}
	}
	return display{}, false
}

func (s *System) x11Display() (display, bool) {
	if s.Getenv("DISPLAY") != "" {
		return display{}, true
	}
	if matches, _ := s.Glob("/tmp/.X11-unix/X[0-9]*"); len(matches) > 0 {
		slices.Sort(matches)
		return display{env: []string{"DISPLAY=:" + strings.TrimPrefix(filepath.Base(matches[0]), "X")}}, true
	}
	return display{}, false
}

// TmuxBuffer copies text into a new buffer of a tmux server, with -w so that
// tmux also hands it to the clipboard of the terminal its most recent client
// runs in, as the server's set-clipboard option allows.
type TmuxBuffer struct {
	Target tmuxctl.Target
}

// SetText puts text in a new tmux buffer.
func (t TmuxBuffer) SetText(ctx context.Context, text []byte) error {
	cmd := t.Target.Command(ctx, "load-buffer", "-w", "-")
	cmd.Stdin = bytes.NewReader(text)
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tmux load-buffer: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
