// Package packet implements the client-facing TCP framing:
//
//	| length u32 | msg_id u16 | payload ... |     (big endian)
//
// length counts msg_id plus payload. The payload is a protobuf message whose
// type is determined by msg_id. TCP is a byte stream, so Read reassembles
// packets that arrive split or coalesced.
//
// After login the connection switches to encrypted packets (WriteSealed and
// ReadSealed), where everything after the length is AES-GCM ciphertext.
package packet

import (
	"encoding/binary"
	"errors"
	"io"

	"github.com/lemigeo/go-socket/internal/secure"
)

const (
	// HeaderSize is the size of the length prefix plus the message ID.
	HeaderSize = 4 + 2

	// MaxBodySize is the largest body (msg_id + payload) Write will produce.
	MaxBodySize = 16 << 20
)

var (
	// ErrTooLarge means a packet announced a body above the reader's limit.
	// The stream is no longer in sync afterwards, so the connection should be
	// dropped.
	ErrTooLarge = errors.New("packet: too large")
	// ErrBadLength means the length prefix cannot even hold a message ID.
	ErrBadLength = errors.New("packet: bad length")
)

// Write writes one packet with a single Write call, so concurrent writers
// that serialize on the connection never interleave header and payload.
func Write(w io.Writer, id uint16, payload []byte) error {
	body := 2 + len(payload)
	if body > MaxBodySize {
		return ErrTooLarge
	}
	buf := make([]byte, HeaderSize+len(payload))
	binary.BigEndian.PutUint32(buf[0:4], uint32(body))
	binary.BigEndian.PutUint16(buf[4:6], id)
	copy(buf[HeaderSize:], payload)
	_, err := w.Write(buf)
	return err
}

// WriteSealed writes one encrypted packet:
//
//	| length u32 | AES-GCM( msg_id u16 | payload ) |
//
// length is the size of the ciphertext (body plus secure.Overhead) and is
// authenticated as associated data, so it cannot be altered undetected. The
// message ID is encrypted along with the payload. Like Write it issues a
// single Write, and it encrypts in place so a packet costs one allocation.
// The caller must serialize WriteSealed calls on one Cipher with the writes
// to the connection, because the counter nonce has to match the wire order.
func WriteSealed(w io.Writer, c *secure.Cipher, id uint16, payload []byte) error {
	if 2+len(payload) > MaxBodySize {
		return ErrTooLarge
	}
	sealedLen := 2 + len(payload) + secure.Overhead
	buf := make([]byte, 4, 4+sealedLen)
	binary.BigEndian.PutUint32(buf, uint32(sealedLen))
	buf = binary.BigEndian.AppendUint16(buf, id)
	buf = append(buf, payload...)
	sealed, err := c.Seal(buf[4:4], buf[4:], buf[:4])
	if err != nil {
		return err
	}
	_, err = w.Write(buf[:4+len(sealed)])
	return err
}

// ReadSealed reads one encrypted packet. maxBody bounds the decrypted body
// (msg_id plus payload) just like in Read, and is checked before anything is
// allocated. A packet that fails authentication yields secure.ErrDecrypt; the
// stream cannot be trusted after that, so the connection should be dropped.
func ReadSealed(r io.Reader, c *secure.Cipher, maxBody int) (id uint16, payload []byte, err error) {
	var hdr [4]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n < 2+secure.Overhead {
		return 0, nil, ErrBadLength
	}
	if uint64(n) > uint64(maxBody)+secure.Overhead {
		return 0, nil, ErrTooLarge
	}
	body := make([]byte, n)
	if _, err = io.ReadFull(r, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	plain, err := c.Open(body[:0], body, hdr[:])
	if err != nil {
		return 0, nil, err
	}
	return binary.BigEndian.Uint16(plain[:2]), plain[2:], nil
}

// Read reads one packet. maxBody bounds the announced body size (msg_id plus
// payload) and is checked before anything is allocated, so a hostile length
// prefix cannot make the server allocate memory. The returned payload is
// freshly allocated and owned by the caller.
func Read(r io.Reader, maxBody int) (id uint16, payload []byte, err error) {
	var hdr [4]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err // io.EOF here means a clean close between packets
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n < 2 {
		return 0, nil, ErrBadLength
	}
	if uint64(n) > uint64(maxBody) {
		return 0, nil, ErrTooLarge
	}
	body := make([]byte, n)
	if _, err = io.ReadFull(r, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return binary.BigEndian.Uint16(body[:2]), body[2:], nil
}
