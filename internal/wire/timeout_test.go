package wire

import (
	"crypto/rand"
	"net"
	"testing"
	"time"
)

// stuckPair returns the writing side of a TCP loopback connection whose peer
// never reads, with small socket buffers so that a few writes fill them. Real
// sockets matter here: net.Pipe has no buffer, and its deadlines behave
// differently from a kernel send buffer that is full but still acknowledged.
func stuckPair(t *testing.T) (writer net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetReadBuffer(4 << 10)
		}
		accepted <- c
	}()
	w, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if tc, ok := w.(*net.TCPConn); ok {
		_ = tc.SetWriteBuffer(4 << 10)
	}
	r := <-accepted
	t.Cleanup(func() { w.Close(); r.Close() })
	return w
}

func bigInput() *Input { return &Input{Data: make([]byte, 256<<10)} }

func TestWriteTimesOutOnPeerThatNeverReads(t *testing.T) {
	for _, compress := range []bool{false, true} {
		name := "plain"
		if compress {
			name = "zstd"
		}
		t.Run(name, func(t *testing.T) {
			nc := stuckPair(t)
			c := NewConn(nc)
			defer c.Close()
			if compress {
				if err := c.EnableSendCompression(); err != nil {
					t.Fatal(err)
				}
			}
			c.SetWriteTimeout(150 * time.Millisecond)

			errc := make(chan error, 1)
			go func() {
				for {
					// Fresh random data every time: zstd must not be able to
					// shrink it, neither within a message nor by matching an
					// earlier one, or the socket buffers never fill up.
					in := bigInput()
					if _, err := rand.Read(in.Data); err != nil {
						errc <- nil
						return
					}
					if err := c.Write(in); err != nil {
						errc <- err
						return
					}
				}
			}()
			select {
			case err := <-errc:
				if err == nil {
					t.Fatal("nil error")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Write to a peer that never reads did not time out")
			}
			// A timed-out write may have sent half a message: the Conn is dead.
			if err := c.Write(&Ping{T: 1}); err == nil {
				t.Fatal("Write after a failed Write succeeded")
			}
		})
	}
}

func TestCloseDoesNotWaitForStuckWriter(t *testing.T) {
	nc := stuckPair(t)
	c := NewConn(nc)
	if err := c.EnableSendCompression(); err != nil {
		t.Fatal(err)
	}
	// No write timeout: the writer stays stuck until the stream is closed.
	writerDone := make(chan error, 1)
	go func() {
		for {
			in := bigInput()
			for i := range in.Data {
				in.Data[i] = byte(i * 2654435761 >> 7)
			}
			if err := c.Write(in); err != nil {
				writerDone <- err
				return
			}
		}
	}()
	// Let the writer fill the socket buffers and block.
	time.Sleep(300 * time.Millisecond)
	select {
	case werr := <-writerDone:
		_ = werr
		t.Fatal("writer was not stuck")
	default:
	}

	closed := make(chan struct{})
	go func() { c.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close blocked behind a stuck writer")
	}
	nc.Close()
	select {
	case werr := <-writerDone:
		_ = werr
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not end once the stream was closed")
	}
	if err := c.Write(&Ping{}); err == nil {
		t.Fatal("Write after Close succeeded")
	}
}
