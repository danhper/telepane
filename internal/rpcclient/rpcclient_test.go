package rpcclient

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/wire"
)

// fakeDaemon accepts one connection, runs serve on it and returns its address.
func fakeDaemon(t *testing.T, serve func(c *wire.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		serve(wire.NewConn(nc))
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	return ln.Addr().String()
}

func TestCallSkipsOtherMessagesAndDecodes(t *testing.T) {
	addr := fakeDaemon(t, func(c *wire.Conn) {
		h, err := wire.ReadHello(c)
		if err != nil || h.Kind != wire.KindRPC || h.Host != "me" {
			return
		}
		_ = wire.Accept(c, h, &wire.HelloAck{})
		m, err := c.Read()
		if err != nil {
			return
		}
		req := m.(*wire.Request)
		_ = c.Write(&wire.Pong{T: 1})
		_ = c.Write(&wire.Response{ID: req.ID + 100, OK: false, Error: "someone else's"})
		raw, _ := wire.Marshal(wire.NewWindowResult{Pane: "%3", Window: "@1", Session: "$0"})
		_ = c.Write(&wire.Response{ID: req.ID, OK: true, Result: raw})
	})
	res, err := NewWindow(context.Background(), Options{Addr: addr, Host: "me"}, wire.NewWindowParams{Name: "x"})
	if err != nil || res.Pane != "%3" || res.Session != "$0" {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestCallErrors(t *testing.T) {
	t.Run("daemon error", func(t *testing.T) {
		addr := fakeDaemon(t, func(c *wire.Conn) {
			h, _ := wire.ReadHello(c)
			_ = wire.Accept(c, h, &wire.HelloAck{})
			m, _ := c.Read()
			_ = c.Write(&wire.Response{ID: m.(*wire.Request).ID, Error: "no such pane"})
		})
		err := KillPane(context.Background(), Options{Addr: addr}, "%1")
		var re *RemoteError
		if !errors.As(err, &re) || err.Error() != "no such pane" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("rejected", func(t *testing.T) {
		addr := fakeDaemon(t, func(c *wire.Conn) {
			_, _ = wire.ReadHello(c)
			_ = wire.Reject(c, &wire.HelloAck{}, "not your daemon")
		})
		err := KillPane(context.Background(), Options{Addr: addr}, "%1")
		if !errors.Is(err, wire.ErrRejected) || !strings.Contains(err.Error(), "not your daemon") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("connection closes", func(t *testing.T) {
		addr := fakeDaemon(t, func(c *wire.Conn) {
			h, _ := wire.ReadHello(c)
			_ = wire.Accept(c, h, &wire.HelloAck{})
		})
		if err := KillPane(context.Background(), Options{Addr: addr}, "%1"); err == nil {
			t.Fatal("expected an error")
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := ln.Addr().String()
		ln.Close()
		err := KillPane(context.Background(), Options{Addr: addr}, "%1")
		if err == nil || !strings.Contains(err.Error(), "cannot reach") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("caller gives up", func(t *testing.T) {
		release := make(chan struct{})
		addr := fakeDaemon(t, func(c *wire.Conn) { <-release })
		t.Cleanup(func() { close(release) })
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if err := KillPane(ctx, Options{Addr: addr}, "%1"); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestCapturePane(t *testing.T) {
	var got wire.CapturePaneParams
	addr := fakeDaemon(t, func(c *wire.Conn) {
		h, _ := wire.ReadHello(c)
		_ = wire.Accept(c, h, &wire.HelloAck{})
		m, _ := c.Read()
		req := m.(*wire.Request)
		if req.Method != wire.MethodCapturePane {
			_ = c.Write(&wire.Response{ID: req.ID, Error: "unexpected " + req.Method})
			return
		}
		_ = wire.Unmarshal(req.Params, &got)
		raw, _ := wire.Marshal(wire.CapturePaneResult{Rows: []string{"a", "b"}})
		_ = c.Write(&wire.Response{ID: req.ID, OK: true, Result: raw})
	})
	rows, err := CapturePane(context.Background(), Options{Addr: addr}, "%4", 3)
	if err != nil || len(rows) != 2 || rows[0] != "a" || rows[1] != "b" {
		t.Fatalf("rows = %q, err = %v", rows, err)
	}
	if got.Pane != "%4" || got.Lines != 3 {
		t.Errorf("daemon got %+v", got)
	}
}

func TestCapturePaneDaemonError(t *testing.T) {
	addr := fakeDaemon(t, func(c *wire.Conn) {
		h, _ := wire.ReadHello(c)
		_ = wire.Accept(c, h, &wire.HelloAck{})
		m, _ := c.Read()
		_ = c.Write(&wire.Response{ID: m.(*wire.Request).ID, Error: "unknown method \"capture-pane\""})
	})
	rows, err := CapturePane(context.Background(), Options{Addr: addr}, "%4", 0)
	var re *RemoteError
	if rows != nil || !errors.As(err, &re) {
		t.Fatalf("rows = %q, err = %v", rows, err)
	}
}

func TestInstallBinaryStreamReusesConn(t *testing.T) {
	// fakeDaemon accepts only a single connection; sending a multi-chunk binary
	// proves InstallBinaryStream reuses that connection across chunks.
	bin := make([]byte, wire.InstallChunkSize+123)
	for i := range bin {
		bin[i] = byte(i)
	}
	var chunks int
	addr := fakeDaemon(t, func(c *wire.Conn) {
		h, err := wire.ReadHello(c)
		if err != nil {
			return
		}
		_ = wire.Accept(c, h, &wire.HelloAck{})
		var received int64
		for {
			m, err := c.Read()
			if err != nil {
				return
			}
			req := m.(*wire.Request)
			var p wire.InstallBinaryParams
			_ = wire.Unmarshal(req.Params, &p)
			chunks++
			received += int64(len(p.Data))
			done := received == int64(len(bin))
			raw, _ := wire.Marshal(wire.InstallBinaryResult{Received: received, Done: done, Restarting: done})
			_ = c.Write(&wire.Response{ID: req.ID, OK: true, Result: raw})
			if done {
				return
			}
		}
	})
	var progress []int
	res, err := InstallBinaryStream(context.Background(), Options{Addr: addr, Host: "me"}, bin, "v9.0.0", func(sent, _ int) {
		progress = append(progress, sent)
	})
	if err != nil || !res.Done || !res.Restarting {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if chunks != 2 || len(progress) != 2 || progress[1] != len(bin) {
		t.Fatalf("chunks = %d, progress = %v", chunks, progress)
	}
}
