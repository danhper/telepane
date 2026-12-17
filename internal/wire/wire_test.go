package wire

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"testing"
	"time"
)

// pipe returns two Conns joined by a synchronous in-memory connection. A
// synchronous pipe makes a missing flush show up as a hang instead of passing
// by accident.
func pipe(t *testing.T) (client, server *Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() {
		a.Close()
		b.Close()
	})
	deadline := time.Now().Add(10 * time.Second)
	_ = a.SetDeadline(deadline)
	_ = b.SetDeadline(deadline)
	return NewConn(a), NewConn(b)
}

func handshake(t *testing.T, client, server *Conn) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		h, err := ReadHello(server)
		if err != nil {
			done <- err
			return
		}
		done <- Accept(server, h, &HelloAck{Host: "srv"})
	}()
	ack, err := ClientHandshake(client, &Hello{Kind: KindAttach, Attach: &AttachParams{Pane: "%1", Cols: 80, Rows: 24}})
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	if !ack.Compress || ack.Host != "srv" {
		t.Fatalf("unexpected ack: %+v", ack)
	}
}

func samples() []Message {
	return []Message{
		&Ping{T: 42},
		&Pong{T: 42},
		&Resize{Cols: 232, Rows: 71},
		&Input{Seq: 7, Data: []byte{0x1b, '[', 'A', 0, 0xc3, 0xa9}},
		&Ack{Frame: 9},
		&Frame{
			ID: 3, Full: true, InputSeq: 7, Cols: 3, Rows: 2,
			Cursor: Cursor{X: 1, Y: 1, Visible: true, Shape: CursorBar, Blink: true},
			Modes:  Modes{Alt: true, Private: []int{1, 1006, 2004}, KeyMode: KeyModeExt2, Keypad: true},
			Title:  "title",
			Lines:  []Line{{Y: 0, Data: []byte("\x1b[31mab\x1b[39m")}, {Y: 1}},
		},
		&Frame{
			ID: 4, Cols: 3, Rows: 2, HistoryReset: true,
			History: [][]byte{[]byte("\x1b[1mold\x1b[0m"), {}, []byte("row")},
		},
		&Hello{
			Proto: ProtoVersion, Kind: KindAttach, Compress: true,
			Attach: &AttachParams{Pane: "%1", Cols: 80, Rows: 24, ReadOnly: true, Scrollback: 5000},
		},
		&HelloAck{Proto: ProtoVersion, OK: true, Scrollback: true, OS: "linux", Arch: "arm64"},
		&Event{Kind: EventExit, Text: "pane closed"},
		&Inventory{Host: "h", Seq: 2, Time: 5, TmuxRunning: true, OS: "darwin", Arch: "amd64", Panes: []Pane{{ID: "%1", Session: "main", Cols: 80, Rows: 24, Options: map[string]string{"@pane_role": "sidebar"}}}},
		&StateFile{Channel: "c", Path: "a/b.json", Data: []byte("{}"), ModTime: 1},
		&StateFile{Channel: "c", Path: "a/b.json", Deleted: true},
		&Request{ID: 1, Method: MethodNewWindow, Params: mustMarshal(&NewWindowParams{Dir: "/tmp", Command: []string{"sh"}})},
		&Response{ID: 1, OK: true, Result: mustMarshal(&NewWindowResult{Pane: "%2"})},
		&Request{ID: 2, Method: MethodInstallBinary, Params: mustMarshal(&InstallBinaryParams{Upload: "u", Offset: 4, Data: []byte("x"), Size: 9, SHA256: make([]byte, 32), Version: "v1.0.0"})},
		&Response{ID: 2, OK: true, Result: mustMarshal(&InstallBinaryResult{Received: 5, Done: true, Restarting: true})},
	}
}

func mustMarshal(v any) []byte {
	b, err := Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("compressed=%v", compressed), func(t *testing.T) {
			client, server := pipe(t)
			if compressed {
				handshake(t, client, server)
			}
			msgs := samples()
			errc := make(chan error, 1)
			go func() {
				for _, m := range msgs {
					if err := server.Write(m); err != nil {
						errc <- err
						return
					}
				}
				errc <- nil
			}()
			// Every message must be readable as soon as it is written, with no
			// later write needed to push it out.
			for i, want := range msgs {
				got, err := client.Read()
				if err != nil {
					t.Fatalf("read %d: %v", i, err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("message %d:\n got %#v\nwant %#v", i, got, want)
				}
			}
			if err := <-errc; err != nil {
				t.Fatalf("write: %v", err)
			}
		})
	}
}

func TestClientToServerStaysUncompressed(t *testing.T) {
	client, server := pipe(t)
	handshake(t, client, server)
	go func() { _ = client.Write(&Input{Seq: 1, Data: []byte("x")}) }()
	m, err := server.Read()
	if err != nil {
		t.Fatal(err)
	}
	if in, ok := m.(*Input); !ok || string(in.Data) != "x" {
		t.Fatalf("got %#v", m)
	}
}

func TestRepeatedRowsCompressAcrossFrames(t *testing.T) {
	var sink bytes.Buffer
	c := NewConn(struct {
		io.Reader
		io.Writer
	}{nil, &sink})
	if err := c.EnableSendCompression(); err != nil {
		t.Fatal(err)
	}
	// Rows that do not resemble each other, so the first frame cannot shrink
	// by matching rows against one another and only matches against earlier
	// frames can make the second one small.
	row := func(i int) []byte {
		sum := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		return fmt.Appendf(nil, "\x1b[3%dm%x\x1b[39m", i%7, sum)
	}
	frame := func(id uint64, first int) *Frame {
		f := &Frame{ID: id, Cols: 80, Rows: 50}
		for y := range 50 {
			f.Lines = append(f.Lines, Line{Y: y, Data: row(first + y)})
		}
		return f
	}
	if err := c.Write(frame(1, 0)); err != nil {
		t.Fatal(err)
	}
	first := sink.Len()
	if got := c.Written(); got != uint64(first) || first == 0 {
		t.Fatalf("Written = %d after %d bytes reached the stream", got, first)
	}
	// The second frame is the first scrolled by one row: every row moved.
	if err := c.Write(frame(2, 1)); err != nil {
		t.Fatal(err)
	}
	second := sink.Len() - first
	if got := c.Written(); got != uint64(first+second) {
		t.Fatalf("Written = %d after %d bytes reached the stream", got, first+second)
	}
	if second*5 > first {
		t.Fatalf("scrolled frame took %d bytes, first frame %d: rows did not compress across frames", second, first)
	}
}

func TestUnknownTypeIsSkipped(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{200, 3, 0xa1, 0x01, 0x02}) // unknown type 200, 3-byte CBOR payload
	c := NewConn(&buf)
	if err := c.Write(&Ping{T: 1}); err != nil {
		t.Fatal(err)
	}
	m, err := c.Read()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := m.(*Ping); !ok || p.T != 1 {
		t.Fatalf("got %#v", m)
	}
}

func TestUnknownFieldIsIgnored(t *testing.T) {
	// A Ping with an extra key 99, as a newer peer might send.
	payload := []byte{0xa2, 0x01, 0x05, 0x18, 0x63, 0x01}
	var buf bytes.Buffer
	buf.WriteByte(byte(TypePing))
	buf.WriteByte(byte(len(payload)))
	buf.Write(payload)
	m, err := NewConn(&buf).Read()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := m.(*Ping); !ok || p.T != 5 {
		t.Fatalf("got %#v", m)
	}
}

func TestOversizedMessageIsRefused(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{byte(TypePing), 0xff, 0xff, 0xff, 0xff, 0x0f}) // length ~4 GiB
	if _, err := NewConn(&buf).Read(); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}

func TestTruncatedMessage(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{byte(TypePing), 10, 0xa1})
	if _, err := NewConn(&buf).Read(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want unexpected EOF", err)
	}
}

func TestRejectedHandshake(t *testing.T) {
	client, server := pipe(t)
	go func() {
		if _, err := ReadHello(server); err == nil {
			_ = Reject(server, &HelloAck{}, "nope")
		}
	}()
	_, err := ClientHandshake(client, &Hello{Kind: KindRPC})
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("got %v, want ErrRejected", err)
	}
}
