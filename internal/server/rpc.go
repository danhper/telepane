package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// rpcIdleTimeout drops an RPC connection that sends nothing for this long, so
// idle callers cannot hold connection slots or partial image uploads forever.
var rpcIdleTimeout = time.Minute

// defaultSession is where new windows go when the tmux server has no session.
const defaultSession = "telepane"

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// serveRPC answers requests until the connection ends. Requests are handled
// one at a time, in order.
func (s *Server) serveRPC(ctx context.Context, c *wire.Conn, log *slog.Logger) {
	c.SetReadTimeout(rpcIdleTimeout)
	var up imageUpload
	defer s.release(&up)
	for {
		m, err := c.Read()
		if err != nil {
			return
		}
		switch m := m.(type) {
		case *wire.Ping:
			if c.Write(&wire.Pong{T: m.T}) != nil {
				return
			}
		case *wire.Request:
			resp, after := s.dispatch(ctx, m, &up)
			if !resp.OK {
				log.Info("rpc failed", "method", m.Method, "err", resp.Error)
			}
			if c.Write(resp) != nil {
				return
			}
			// While a teleport client waits for the other daemon to scan
			// a work tree or resume an agent it cannot send us anything.
			idle := rpcIdleTimeout
			if resp.OK && up.size == 0 {
				switch m.Method {
				case wire.MethodTeleportInspect, wire.MethodTeleportPrepare, wire.MethodTeleportExport,
					wire.MethodTeleportRead, wire.MethodTeleportWrite:
					idle += wire.TeleportTimeout
				}
			}
			c.SetReadTimeout(idle)
			if after != nil {
				after()
			}
		}
	}
}

// dispatch runs a request. up holds the connection's image upload. The
// returned func, when not nil, runs once the response has been written.
func (s *Server) dispatch(ctx context.Context, req *wire.Request, up *imageUpload) (*wire.Response, func()) {
	resp := &wire.Response{ID: req.ID}
	var result any
	var after func()
	var err error
	switch req.Method {
	case wire.MethodNewWindow:
		var p wire.NewWindowParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.newWindow(ctx, p)
	case wire.MethodKillPane:
		var p wire.PaneRef
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		err = s.killPane(ctx, p)
	case wire.MethodCapturePane:
		var p wire.CapturePaneParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.capturePane(ctx, p)
	case wire.MethodPutImage:
		var p wire.PutImageParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			s.release(up)
			break
		}
		result, err = s.putImage(ctx, up, p)
	case wire.MethodInstallBinary:
		var p wire.InstallBinaryParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		var res *wire.InstallBinaryResult
		res, after, err = s.installBinary(p)
		result = res
	case wire.MethodNotify:
		var p wire.NotifyParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.notifier.Handle(ctx, p)
	case wire.MethodTeleportInspect:
		var p wire.TeleportInspectParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.teleportInspect(ctx, p)
	case wire.MethodTeleportExport:
		var p wire.TeleportInspectParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.teleportExport(ctx, p)
	case wire.MethodTeleportPrepare:
		var p wire.TeleportPrepareParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.teleportPrepare(ctx, p)
	case wire.MethodTeleportRead:
		var p wire.TeleportReadParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.teleportRead(p)
	case wire.MethodTeleportWrite:
		var p wire.TeleportWriteParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.teleportWrite(ctx, p)
	case wire.MethodTeleportImport:
		var p wire.TeleportImportParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		result, err = s.teleportImport(ctx, p)
	case wire.MethodTeleportFinish:
		var p wire.TeleportFinishParams
		if err = wire.Unmarshal(req.Params, &p); err != nil {
			err = fmt.Errorf("bad parameters: %w", err)
			break
		}
		err = s.teleportFinish(ctx, p)
	default:
		err = fmt.Errorf("unknown method %q", req.Method)
	}
	if err != nil {
		resp.Error = err.Error()
		return resp, nil
	}
	resp.OK = true
	if result != nil {
		raw, merr := wire.Marshal(result)
		if merr != nil {
			resp.OK = false
			resp.Error = merr.Error()
			return resp, nil
		}
		resp.Result = raw
	}
	return resp, after
}

func (s *Server) newWindow(ctx context.Context, p wire.NewWindowParams) (*wire.NewWindowResult, error) {
	if p.Dir != "" {
		st, err := os.Stat(p.Dir)
		if err != nil {
			return nil, fmt.Errorf("directory %q: %w", p.Dir, unwrapPathErr(err))
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("directory %q is not a directory", p.Dir)
		}
	}
	if strings.ContainsFunc(p.Name, isControl) {
		return nil, errors.New("window name contains control characters")
	}
	var envArgs []string
	for k, v := range p.Env {
		if !envNameRE.MatchString(k) {
			return nil, fmt.Errorf("environment variable name %q is not a plain name", k)
		}
		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("environment variable %s contains a NUL byte", k)
		}
		envArgs = append(envArgs, "-e", k+"="+v)
	}
	for _, a := range p.Command {
		if strings.ContainsRune(a, 0) {
			return nil, errors.New("command contains a NUL byte")
		}
	}
	var cmdArgs []string
	switch len(p.Command) {
	case 0:
	case 1:
		// tmux hands a lone argument to a shell, which would reinterpret
		// quotes and spaces in it. env runs it directly.
		if strings.Contains(p.Command[0], "=") {
			return nil, errors.New("a command given as a single word must not contain '='")
		}
		cmdArgs = []string{"--", "env", "--", p.Command[0]}
	default:
		cmdArgs = append([]string{"--"}, p.Command...)
	}

	common := []string{"-d", "-P", "-F", "#{pane_id} #{window_id} #{session_id}"}
	if p.Dir != "" {
		common = append(common, "-c", p.Dir)
	}
	if p.Name != "" {
		common = append(common, "-n", p.Name)
	}
	common = append(common, envArgs...)

	var args []string
	session := p.Session
	if session == "" {
		session = s.latestSession(ctx)
	}
	if session != "" {
		target := "=" + session + ":"
		if strings.HasPrefix(session, "$") {
			target = session + ":"
		}
		if _, err := s.o.Target.Run(ctx, "has-session", "-t", target); err != nil {
			if p.Session != "" {
				return nil, fmt.Errorf("session %q does not exist", p.Session)
			}
			session = ""
		} else {
			args = append([]string{"new-window"}, common...)
			args = append(args, "-t", target)
		}
	}
	if session == "" {
		args = append([]string{"new-session"}, common...)
		args = append(args, "-s", defaultSession)
	}
	args = append(args, cmdArgs...)

	out, err := s.o.Target.Run(ctx, args...)
	if err != nil {
		return nil, err
	}
	f := strings.Fields(out)
	if len(f) != 3 {
		return nil, fmt.Errorf("unexpected tmux output %q", out)
	}
	return &wire.NewWindowResult{Pane: f[0], Window: f[1], Session: f[2]}, nil
}

// latestSession returns the id of the most recently active session, or "".
func (s *Server) latestSession(ctx context.Context) string {
	out, err := s.o.Target.Run(ctx, "list-sessions", "-F", "#{session_activity} #{session_id}")
	if err != nil {
		return ""
	}
	var bestID string
	var bestT int64 = -1
	for line := range strings.SplitSeq(out, "\n") {
		ts, id, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		t, err := strconv.ParseInt(ts, 10, 64)
		if err == nil && t > bestT {
			bestT, bestID = t, id
		}
	}
	return bestID
}

func (s *Server) killPane(ctx context.Context, p wire.PaneRef) error {
	if !paneIDRE.MatchString(p.Pane) {
		return fmt.Errorf("%q is not a pane id", p.Pane)
	}
	_, err := s.o.Target.Run(ctx, "kill-pane", "-t", p.Pane)
	return err
}

// capturePane returns what a pane shows, optionally with ANSI sequences and
// scrollback history.
func (s *Server) capturePane(ctx context.Context, p wire.CapturePaneParams) (*wire.CapturePaneResult, error) {
	if !paneIDRE.MatchString(p.Pane) {
		return nil, fmt.Errorf("%q is not a pane id", p.Pane)
	}
	if p.Lines < 0 {
		return nil, fmt.Errorf("lines must not be negative, got %d", p.Lines)
	}
	args := []string{"capture-pane", "-p"}
	if p.ANSI {
		args = append(args, "-e")
	}
	switch {
	case p.History < 0:
		args = append(args, "-S", "-")
	case p.History > 0:
		h := min(p.History, 100_000)
		args = append(args, "-S", "-"+strconv.Itoa(h))
	}
	args = append(args, "-t", p.Pane)
	out, err := s.o.Target.Run(ctx, args...)
	if err != nil {
		return nil, err
	}
	rows := strings.Split(out, "\n")
	for len(rows) > 0 && strings.TrimSpace(rows[len(rows)-1]) == "" {
		rows = rows[:len(rows)-1]
	}
	if p.Lines > 0 && len(rows) > p.Lines {
		rows = rows[len(rows)-p.Lines:]
	}
	return &wire.CapturePaneResult{Rows: rows}, nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

func unwrapPathErr(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
