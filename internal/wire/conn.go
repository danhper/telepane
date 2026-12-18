package wire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/klauspost/compress/zstd"
)

// MaxMessageSize is the largest payload a Conn accepts or sends.
const MaxMessageSize = 16 << 20

// zstdWindow bounds the memory each side keeps for the compressed stream. It
// is far larger than a frame, so rows repeated from recent frames still match.
const zstdWindow = 1 << 20

// ErrTooLarge is returned for a message larger than MaxMessageSize.
var ErrTooLarge = errors.New("wire: message too large")

// Conn frames messages on a byte stream. Write is safe for concurrent use.
// Read must be called from one goroutine at a time.
type Conn struct {
	raw io.ReadWriter

	// writeTimeout and readTimeout bound each Write and Read when the stream
	// supports deadlines; zero means unbounded.
	writeTimeout atomic.Int64
	readTimeout  atomic.Int64
	closed       atomic.Bool

	// written counts the bytes handed to the stream, after compression.
	written atomic.Uint64

	wmu  sync.Mutex
	bw   *bufio.Writer
	enc  *zstd.Encoder
	werr error // set once a write failed part way; the stream is then unusable

	br  *bufio.Reader
	dec *zstd.Decoder
}

// NewConn wraps a byte stream, normally a net.Conn. Closing the stream is the
// caller's job.
func NewConn(rw io.ReadWriter) *Conn {
	c := &Conn{raw: rw, br: bufio.NewReaderSize(rw, 32<<10)}
	c.bw = bufio.NewWriterSize(countingWriter{rw, &c.written}, 32<<10)
	return c
}

// countingWriter adds what it writes to n.
type countingWriter struct {
	w io.Writer
	n *atomic.Uint64
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(uint64(max(n, 0)))
	return n, err
}

// Written is the number of bytes written to the stream so far: what the
// messages cost on the link, after compression. The difference around a Write
// is the cost of that message, give or take one that another goroutine wrote
// at the same time.
func (c *Conn) Written() uint64 { return c.written.Load() }

// ErrClosed is returned by Write after Close.
var ErrClosed = errors.New("wire: connection closed")

// deadliner is implemented by streams, such as net.Conn, that can bound writes.
type deadliner interface {
	SetWriteDeadline(t time.Time) error
}

// readDeadliner is implemented by streams, such as net.Conn, that can bound reads.
type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

// SetWriteTimeout bounds every later Write to d, when the underlying stream
// supports write deadlines (a net.Conn does). A peer that stops reading would
// otherwise block Write forever once the socket buffer fills. A Write that
// fails, a timeout included, may have sent only part of a message, so the Conn
// is then failed: every later Write returns the same error. Zero removes the
// bound.
func (c *Conn) SetWriteTimeout(d time.Duration) { c.writeTimeout.Store(int64(d)) }

// SetReadTimeout bounds every later Read to d, when the underlying stream
// supports read deadlines. Zero removes the bound.
func (c *Conn) SetReadTimeout(d time.Duration) { c.readTimeout.Store(int64(d)) }

// CancelRead interrupts a blocked Read by expiring the stream's read deadline,
// reporting whether the underlying stream supports read deadlines.
func (c *Conn) CancelRead() bool {
	if dl, ok := c.raw.(readDeadliner); ok {
		_ = dl.SetReadDeadline(time.Unix(1, 0))
		return true
	}
	return false
}

// CancelWrite interrupts a blocked Write by expiring the stream's write
// deadline, reporting whether the underlying stream supports write deadlines.
func (c *Conn) CancelWrite() bool {
	if dl, ok := c.raw.(deadliner); ok {
		_ = dl.SetWriteDeadline(time.Unix(1, 0))
		return true
	}
	return false
}

// Write sends one message and flushes it.
func (c *Conn) Write(m Message) error {
	payload, err := cbor.Marshal(m)
	if err != nil {
		return fmt.Errorf("wire: encode %T: %w", m, err)
	}
	if len(payload) > MaxMessageSize {
		return ErrTooLarge
	}
	var hdr [1 + binary.MaxVarintLen64]byte
	hdr[0] = byte(m.WireType())
	n := 1 + binary.PutUvarint(hdr[1:], uint64(len(payload)))

	c.wmu.Lock()
	defer c.wmu.Unlock()
	// Close cannot take wmu while a writer is stuck, so the writer finishes
	// the encoder's shutdown when it is done.
	defer c.releaseIfClosed()
	if c.werr != nil {
		return c.werr
	}
	if c.closed.Load() {
		return ErrClosed
	}
	if d := time.Duration(c.writeTimeout.Load()); d > 0 {
		if dl, ok := c.raw.(deadliner); ok {
			_ = dl.SetWriteDeadline(time.Now().Add(d))
		}
	}
	if err := c.send(hdr[:n], payload); err != nil {
		c.werr = err
		return err
	}
	return nil
}

// send writes one framed message. The caller holds wmu.
func (c *Conn) send(hdr, payload []byte) error {
	// The bufio.Writer makes header and payload, or a whole compressed block,
	// reach the stream as one write.
	if c.enc != nil {
		if _, err := c.enc.Write(hdr); err != nil {
			return err
		}
		if _, err := c.enc.Write(payload); err != nil {
			return err
		}
		if err := c.enc.Flush(); err != nil {
			return err
		}
	} else {
		if _, err := c.bw.Write(hdr); err != nil {
			return err
		}
		if _, err := c.bw.Write(payload); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

// Read returns the next message. Messages of unknown type are skipped.
func (c *Conn) Read() (Message, error) {
	for {
		if d := time.Duration(c.readTimeout.Load()); d > 0 {
			if dl, ok := c.raw.(readDeadliner); ok {
				_ = dl.SetReadDeadline(time.Now().Add(d))
			}
		}
		t, err := c.br.ReadByte()
		if err != nil {
			return nil, err
		}
		size, err := binary.ReadUvarint(c.br)
		if err != nil {
			return nil, unexpectedEOF(err)
		}
		if size > MaxMessageSize {
			return nil, ErrTooLarge
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return nil, unexpectedEOF(err)
		}
		ctor, ok := registry[Type(t)]
		if !ok {
			continue
		}
		m := ctor()
		if err := cbor.Unmarshal(payload, m); err != nil {
			return nil, fmt.Errorf("wire: decode type %d: %w", t, err)
		}
		return m, nil
	}
}

func unexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// EnableSendCompression makes every later Write go through one continuous zstd
// stream. Call it right after writing the message that announces it.
func (c *Conn) EnableSendCompression() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.enc != nil {
		return nil
	}
	enc, err := zstd.NewWriter(c.bw,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(zstdWindow),
	)
	if err != nil {
		return err
	}
	c.enc = enc
	return nil
}

// EnableRecvCompression makes every later Read decode one continuous zstd
// stream. Call it from the reading goroutine, right after reading the message
// that announces it.
func (c *Conn) EnableRecvCompression() error {
	if c.dec != nil {
		return nil
	}
	// The decoder reads from the existing bufio.Reader so bytes it already
	// buffered past the announcing message are not lost.
	dec, err := zstd.NewReader(c.br,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(zstdWindow),
	)
	if err != nil {
		return err
	}
	c.dec = dec
	c.br = bufio.NewReaderSize(dec, 32<<10)
	return nil
}

// releaseIfClosed shuts the encoder down once Close has been called. The
// caller holds wmu.
func (c *Conn) releaseIfClosed() {
	if c.closed.Load() && c.enc != nil {
		// The stream is going away; whatever the encoder would still emit is
		// of no use, so its error is ignored.
		_ = c.enc.Close()
		c.enc = nil
	}
}

// Close releases the compression state and fails later Writes. It does not
// close the stream, and it never waits for a Write that is stuck on a dead
// peer: that Write ends when the stream is closed or its deadline passes, and
// then releases the encoder itself. Close the stream before or after as
// appropriate.
func (c *Conn) Close() {
	c.closed.Store(true)
	if c.wmu.TryLock() {
		c.releaseIfClosed()
		c.wmu.Unlock()
	}
	if c.dec != nil {
		c.dec.Close()
	}
}

// ErrRejected is wrapped by ClientHandshake when the server refuses.
var ErrRejected = errors.New("wire: rejected by server")

// ClientHandshake sends h and reads the server's reply. It fills in h.Proto
// and h.Compress.
func ClientHandshake(c *Conn, h *Hello) (*HelloAck, error) {
	h.Proto = ProtoVersion
	h.Compress = true
	if err := c.Write(h); err != nil {
		return nil, err
	}
	m, err := c.Read()
	if err != nil {
		return nil, err
	}
	ack, ok := m.(*HelloAck)
	if !ok {
		return nil, fmt.Errorf("wire: expected HelloAck, got %T", m)
	}
	if !ack.OK {
		return ack, fmt.Errorf("%w: %s", ErrRejected, ack.Error)
	}
	if ack.Compress {
		if err := c.EnableRecvCompression(); err != nil {
			return nil, err
		}
	}
	return ack, nil
}

// ReadHello reads the client's Hello on the server side. A caller that gets a
// Hello with the wrong Proto should Reject it.
func ReadHello(c *Conn) (*Hello, error) {
	m, err := c.Read()
	if err != nil {
		return nil, err
	}
	h, ok := m.(*Hello)
	if !ok {
		return nil, fmt.Errorf("wire: expected Hello, got %T", m)
	}
	return h, nil
}

// Accept sends a successful HelloAck for h, turning compression on when the
// client offered it. It fills in ack.Proto, ack.OK and ack.Compress.
func Accept(c *Conn, h *Hello, ack *HelloAck) error {
	ack.Proto = ProtoVersion
	ack.OK = true
	ack.Error = ""
	ack.Compress = h.Compress
	if err := c.Write(ack); err != nil {
		return err
	}
	if ack.Compress {
		return c.EnableSendCompression()
	}
	return nil
}

// Reject sends a failed HelloAck carrying reason.
func Reject(c *Conn, ack *HelloAck, reason string) error {
	ack.Proto = ProtoVersion
	ack.OK = false
	ack.Error = reason
	ack.Compress = false
	return c.Write(ack)
}
