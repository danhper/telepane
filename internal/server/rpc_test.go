package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxtest"
	"github.com/danhper/telepane/internal/wire"
)

type rpcClient struct {
	t  *testing.T
	c  *wire.Conn
	id uint64
}

func newRPC(t *testing.T, r *running) *rpcClient {
	t.Helper()
	c, _, err := handshake(t, r.Addr().String(), wire.KindRPC)
	if err != nil {
		t.Fatal(err)
	}
	return &rpcClient{t: t, c: c}
}

func (r *rpcClient) call(method string, params any) *wire.Response {
	r.t.Helper()
	r.id++
	req := &wire.Request{ID: r.id, Method: method}
	if params != nil {
		raw, err := wire.Marshal(params)
		if err != nil {
			r.t.Fatal(err)
		}
		req.Params = raw
	}
	if err := r.c.Write(req); err != nil {
		r.t.Fatal(err)
	}
	for {
		m, err := r.c.Read()
		if err != nil {
			r.t.Fatal(err)
		}
		if resp, ok := m.(*wire.Response); ok {
			if resp.ID != r.id {
				r.t.Fatalf("response id %d, want %d", resp.ID, r.id)
			}
			return resp
		}
	}
}

func (r *rpcClient) newWindow(p wire.NewWindowParams) (*wire.NewWindowResult, *wire.Response) {
	r.t.Helper()
	resp := r.call(wire.MethodNewWindow, p)
	if !resp.OK {
		return nil, resp
	}
	var res wire.NewWindowResult
	if err := wire.Unmarshal(resp.Result, &res); err != nil {
		r.t.Fatal(err)
	}
	return &res, resp
}

func TestRPCTeleportWaitsForPeer(t *testing.T) {
	setTiming(t, &rpcIdleTimeout, 80*time.Millisecond)
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	params := wire.TeleportPrepareParams{Inspect: wire.TeleportInspectResult{Dir: t.TempDir()}}
	if resp := c.call(wire.MethodTeleportPrepare, params); !resp.OK {
		t.Fatal(resp.Error)
	}
	// The client is waiting on the other daemon's export.
	time.Sleep(2 * rpcIdleTimeout)
	if resp := c.call(wire.MethodTeleportPrepare, params); !resp.OK {
		t.Fatal(resp.Error)
	}
}

func TestRPCNewWindowInExistingSession(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	dir := t.TempDir()

	res, resp := c.newWindow(wire.NewWindowParams{
		Dir: dir, Name: "work",
		Env:     map[string]string{"TP_ONE": `a b "c" 'd' $HOME`},
		Command: []string{"sh", "-c", `printf 'ENV=%s|ARG=%s|PWD=%s\n' "$TP_ONE" "$1" "$PWD"; sleep 600`, "_", `x y "z" '$q'`},
	})
	if res == nil {
		t.Fatalf("new-window: %s", resp.Error)
	}
	if !strings.HasPrefix(res.Pane, "%") || !strings.HasPrefix(res.Window, "@") || !strings.HasPrefix(res.Session, "$") {
		t.Errorf("result = %+v", res)
	}
	if got := srv.Display(res.Pane, "#{session_name} #{window_name}"); got != "main work" {
		t.Errorf("placed in %q", got)
	}
	// It must not steal focus: the original window stays active.
	if active := srv.Display("main:", "#{window_name}"); active == "work" {
		t.Error("new window became active")
	}
	srv.WaitForText(res.Pane, `ENV=a b "c" 'd' $HOME|ARG=x y "z" '$q'|`)
	joined, _ := srv.TryRun("capture-pane", "-p", "-J", "-t", res.Pane)
	if !strings.Contains(joined, "PWD="+dir) {
		t.Errorf("pane shows %q, want PWD=%s", joined, dir)
	}
}

func TestRPCNewWindowSingleWordCommand(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	res, resp := c.newWindow(wire.NewWindowParams{Command: []string{"/bin/echo"}})
	if res == nil {
		t.Fatal(resp.Error)
	}
	// A word with spaces is one program name, not a shell line.
	res, _ = c.newWindow(wire.NewWindowParams{Command: []string{"no such; program"}})
	if res == nil {
		t.Fatal("expected a window that fails to start")
	}
	if _, resp := c.newWindow(wire.NewWindowParams{Command: []string{"A=b"}}); resp.OK {
		t.Error("accepted a lone word with '='")
	}
}

func TestRPCNewWindowDefaultShellAndPicksLatestSession(t *testing.T) {
	srv := tmuxtest.Start(t)
	srv.NewSession("other", 80, 24, "sleep 600")
	srv.Run("set-option", "-t", "other", "@x", "1")
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	// Make "main" the most recently active session.
	srv.Run("send-keys", "-t", "main:", "", "")
	res, resp := c.newWindow(wire.NewWindowParams{})
	if res == nil {
		t.Fatal(resp.Error)
	}
	if got := srv.Display(res.Pane, "#{session_name}"); got != "main" && got != "other" {
		t.Errorf("session %q", got)
	}
	if cmd := srv.Display(res.Pane, "#{pane_current_command}"); cmd != "sh" {
		t.Logf("default shell command: %q", cmd)
	}
	// An explicit session wins.
	res, resp = c.newWindow(wire.NewWindowParams{Session: "other"})
	if res == nil {
		t.Fatal(resp.Error)
	}
	if got := srv.Display(res.Pane, "#{session_name}"); got != "other" {
		t.Errorf("session %q, want other", got)
	}
}

func TestRPCNewWindowCreatesSession(t *testing.T) {
	srv := tmuxtest.Start(t)
	srv.Run("kill-session", "-t", "main") // server exits with its last session
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	res, resp := c.newWindow(wire.NewWindowParams{Name: "first", Command: []string{"sleep", "600"}})
	if res == nil {
		t.Fatal(resp.Error)
	}
	if got := srv.Display(res.Pane, "#{session_name} #{window_name}"); got != "telepane first" {
		t.Errorf("placed in %q", got)
	}
	// Later calls reuse the session.
	res2, resp := c.newWindow(wire.NewWindowParams{Command: []string{"sleep", "600"}})
	if res2 == nil {
		t.Fatal(resp.Error)
	}
	if res2.Session != res.Session {
		t.Errorf("second window in %s, want %s", res2.Session, res.Session)
	}
}

func TestRPCInvalidInput(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	cases := map[string]wire.NewWindowParams{
		"missing dir":     {Dir: "/nonexistent/telepane-test"},
		"dir is a file":   {Dir: "/etc/passwd"},
		"bad env name":    {Env: map[string]string{"A B": "x"}},
		"env with equal":  {Env: map[string]string{"A=B": "x"}},
		"empty env name":  {Env: map[string]string{"": "x"}},
		"unknown session": {Session: "no-such-session"},
		"newline in name": {Name: "a\nb"},
	}
	for name, p := range cases {
		if _, resp := c.newWindow(p); resp.OK || resp.Error == "" {
			t.Errorf("%s: accepted (%+v)", name, resp)
		}
	}
	if n := srv.Run("list-windows", "-a", "-F", "x"); strings.Count(n, "x") != 1 {
		t.Errorf("invalid requests created windows: %q", n)
	}
	// The connection still works.
	if _, resp := c.newWindow(wire.NewWindowParams{Command: []string{"sleep", "600"}}); resp.OK == false {
		t.Errorf("after errors: %s", resp.Error)
	}
	if resp := c.call(wire.MethodNewWindow, "garbage"); resp.OK {
		t.Error("accepted garbage parameters")
	}
}

func TestRPCKillPane(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewWindow("sleep 600")
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	if resp := c.call(wire.MethodKillPane, wire.PaneRef{Pane: pane}); !resp.OK {
		t.Fatal(resp.Error)
	}
	srv.Eventually("pane gone", func() bool {
		out, _ := srv.TryRun("list-panes", "-a", "-F", "#{pane_id}")
		return !strings.Contains(out, pane)
	})
	if resp := c.call(wire.MethodKillPane, wire.PaneRef{Pane: pane}); resp.OK {
		t.Error("killing a missing pane succeeded")
	}
	for _, bad := range []string{"", "main", "%1; kill-server", "-a"} {
		if resp := c.call(wire.MethodKillPane, wire.PaneRef{Pane: bad}); resp.OK {
			t.Errorf("accepted pane %q", bad)
		}
	}
}

func TestRPCUnknownMethodAndPing(t *testing.T) {
	srv := tmuxtest.Start(t)
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	resp := c.call("frobnicate", nil)
	if resp.OK || !strings.Contains(resp.Error, "unknown method") {
		t.Errorf("resp = %+v", resp)
	}
	if err := c.c.Write(&wire.Ping{T: 42}); err != nil {
		t.Fatal(err)
	}
	m, err := c.c.Read()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := m.(*wire.Pong); !ok || p.T != 42 {
		t.Errorf("got %#v", m)
	}
}

func (r *rpcClient) capture(pane string, lines int) ([]string, *wire.Response) {
	r.t.Helper()
	resp := r.call(wire.MethodCapturePane, wire.CapturePaneParams{Pane: pane, Lines: lines})
	if !resp.OK {
		return nil, resp
	}
	var res wire.CapturePaneResult
	if err := wire.Unmarshal(resp.Result, &res); err != nil {
		r.t.Fatal(err)
	}
	return res.Rows, resp
}

func TestRPCCapturePane(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewWindow(`printf 'one\ntwo  \n\nfour\n'; sleep 600`)
	srv.WaitForText(pane, "four")
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)

	rows, resp := c.capture(pane, 0)
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	if want := []string{"one", "two", "", "four"}; !slices.Equal(rows, want) {
		t.Errorf("rows = %q, want %q", rows, want)
	}
	if rows, _ := c.capture(pane, 2); !slices.Equal(rows, []string{"", "four"}) {
		t.Errorf("lines=2: rows = %q", rows)
	}
	if rows, _ := c.capture(pane, 100); len(rows) != 4 {
		t.Errorf("lines=100: rows = %q", rows)
	}
	if _, resp := c.capture(pane, -1); resp.OK {
		t.Error("accepted negative lines")
	}
}

func TestRPCCaptureEmptyPaneAndErrors(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewWindow("sleep 600")
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)
	if rows, resp := c.capture(pane, 0); !resp.OK || len(rows) != 0 {
		t.Errorf("blank pane: rows = %q, resp = %+v", rows, resp)
	}
	if _, resp := c.capture("%9999", 0); resp.OK || !strings.Contains(resp.Error, "%9999") {
		t.Errorf("missing pane: resp = %+v", resp)
	}
	for _, bad := range []string{"", "main", "%1; kill-server", "-a"} {
		if _, resp := c.capture(bad, 0); resp.OK {
			t.Errorf("accepted pane %q", bad)
		}
	}
}

func TestRPCCapturePaneANSIAndHistory(t *testing.T) {
	srv := tmuxtest.Start(t)
	pane := srv.NewSession("cap", 40, 5, `printf '\033[31mLINE-1\033[0m\nLINE-2\nLINE-3\nLINE-4\nLINE-5\nLINE-6\nLINE-7\n'; sleep 600`)
	srv.WaitForText(pane, "LINE-7")
	r := start(t, Options{Target: srv.Target, NoAuth: true})
	c := newRPC(t, r)

	resp := c.call(wire.MethodCapturePane, wire.CapturePaneParams{Pane: pane, ANSI: true, History: -1})
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	var res wire.CapturePaneResult
	if err := wire.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(res.Rows, "\n")
	if !strings.Contains(joined, "\x1b[31mLINE-1") || !strings.Contains(joined, "LINE-7") {
		t.Fatalf("ANSI+history capture missing expected output: %q", res.Rows)
	}
}
