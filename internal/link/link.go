// Package link implements the framed TCP link between the gateway and the
// game server.
//
// Wire format (big endian):
//
//	| length uint32 | kind uint8 | session uint64 | msg_id uint16 | payload ... |
//
// length counts everything after the length field itself. A single TCP
// connection multiplexes all client sessions of one gateway. msg_id and
// payload are the client's protobuf message, carried through unchanged; the
// gateway never decodes game messages. msg_id is 0 for frames without one
// (Connect, Disconnect).
package link

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// Kind identifies the type of a frame.
type Kind uint8

const (
	// KindConnect (gateway -> game): a new client session. Payload is the
	// authenticated player ID.
	KindConnect Kind = 1
	// KindDisconnect (both ways): the session ended. Gateway -> game means the
	// client went away; game -> gateway means the server wants it closed.
	KindDisconnect Kind = 2
	// KindData (both ways): opaque application payload for a session.
	KindData Kind = 3
)

// Frame is one message on the link.
type Frame struct {
	Kind    Kind
	Session uint64
	MsgID   uint16
	Payload []byte
}

const (
	headerSize = 1 + 8 + 2 // kind + session + msg_id

	// MaxFrameSize bounds the size of a frame body (kind + session + payload).
	MaxFrameSize = 64 << 10

	writeTimeout = 10 * time.Second
)

var (
	ErrFrameTooLarge = errors.New("link: frame too large")
	ErrBadFrame      = errors.New("link: malformed frame")
)

// WriteFrame writes f to w using a single Write call.
func WriteFrame(w io.Writer, f Frame) error {
	n := headerSize + len(f.Payload)
	if n > MaxFrameSize {
		return ErrFrameTooLarge
	}
	buf := make([]byte, 4+n)
	binary.BigEndian.PutUint32(buf[0:4], uint32(n))
	buf[4] = byte(f.Kind)
	binary.BigEndian.PutUint64(buf[5:13], f.Session)
	binary.BigEndian.PutUint16(buf[13:15], f.MsgID)
	copy(buf[15:], f.Payload)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one frame from r. The returned payload is freshly allocated.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n < headerSize {
		return Frame{}, ErrBadFrame
	}
	if n > MaxFrameSize {
		return Frame{}, ErrFrameTooLarge
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return Frame{
		Kind:    Kind(buf[0]),
		Session: binary.BigEndian.Uint64(buf[1:9]),
		MsgID:   binary.BigEndian.Uint16(buf[9:11]),
		Payload: buf[11:],
	}, nil
}

// Link wraps a connection with a bounded outgoing queue and a dedicated
// writer goroutine, so producers never block on the network.
type Link struct {
	conn net.Conn
	out  chan Frame
	done chan struct{}
	once sync.Once
}

// New creates a Link. queue is the capacity of the outgoing frame queue.
func New(conn net.Conn, queue int) *Link {
	if queue <= 0 {
		queue = 1024
	}
	return &Link{
		conn: conn,
		out:  make(chan Frame, queue),
		done: make(chan struct{}),
	}
}

func (l *Link) RemoteAddr() net.Addr { return l.conn.RemoteAddr() }

// Done is closed when the link is closed.
func (l *Link) Done() <-chan struct{} { return l.done }

// Send queues f without blocking. It returns false if the frame was not
// queued. A full queue means the peer cannot keep up, so the link is closed
// rather than letting one slow peer stall every producer.
func (l *Link) Send(f Frame) bool {
	select {
	case <-l.done:
		return false
	default:
	}
	select {
	case l.out <- f:
		return true
	default:
		l.Close()
		return false
	}
}

// Close closes the link. It is safe to call more than once.
func (l *Link) Close() {
	l.once.Do(func() {
		close(l.done)
		_ = l.conn.Close()
	})
}

// Run starts the writer goroutine and reads frames until the connection
// fails, calling handle for each one on the calling goroutine. It always
// closes the link before returning.
func (l *Link) Run(handle func(Frame)) error {
	go l.writeLoop()
	br := bufio.NewReaderSize(l.conn, 32<<10)
	for {
		f, err := ReadFrame(br)
		if err != nil {
			l.Close()
			return err
		}
		handle(f)
	}
}

func (l *Link) writeLoop() {
	bw := bufio.NewWriterSize(l.conn, 32<<10)
	// write returns false when the connection is unusable. An oversized frame
	// is a bug in the producer, not a connection error, so it is skipped.
	write := func(f Frame) bool {
		if err := WriteFrame(bw, f); err != nil && !errors.Is(err, ErrFrameTooLarge) {
			l.Close()
			return false
		}
		return true
	}
	for {
		select {
		case <-l.done:
			return
		case f := <-l.out:
			_ = l.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if !write(f) {
				return
			}
			// Drain what is already queued so a broadcast leaves in a few
			// syscalls instead of one per frame.
		drain:
			for {
				select {
				case f = <-l.out:
					if !write(f) {
						return
					}
				default:
					break drain
				}
			}
			_ = l.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := bw.Flush(); err != nil {
				l.Close()
				return
			}
		}
	}
}
