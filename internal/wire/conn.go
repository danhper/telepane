package wire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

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

	wmu sync.Mutex
	bw  *bufio.Writer
	enc *zstd.Encoder

	br  *bufio.Reader
	dec *zstd.Decoder
}

// NewConn wraps a byte stream, normally a net.Conn. Closing the stream is the
// caller's job.
func NewConn(rw io.ReadWriter) *Conn {
	return &Conn{
		raw: rw,
		bw:  bufio.NewWriterSize(rw, 32<<10),
		br:  bufio.NewReaderSize(rw, 32<<10),
	}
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
	// The bufio.Writer makes header and payload, or a whole compressed block,
	// reach the stream as one write.
	if c.enc != nil {
		if _, err := c.enc.Write(hdr[:n]); err != nil {
			return err
		}
		if _, err := c.enc.Write(payload); err != nil {
			return err
		}
		if err := c.enc.Flush(); err != nil {
			return err
		}
	} else {
		if _, err := c.bw.Write(hdr[:n]); err != nil {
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

// Close releases the compression state. It does not close the stream.
func (c *Conn) Close() {
	c.wmu.Lock()
	if c.enc != nil {
		// The stream is going away; whatever the encoder would still emit is
		// of no use, so its error is ignored.
		_ = c.enc.Close()
	}
	c.wmu.Unlock()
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
