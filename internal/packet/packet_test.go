package packet

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/lemigeo/go-socket/internal/secure"
)

// ciphers returns a connected pair: what the client seals the server opens.
func ciphers(t *testing.T) (clientSend, serverRecv *secure.Cipher) {
	t.Helper()
	h, err := secure.NewHandshake()
	if err != nil {
		t.Fatal(err)
	}
	serverPub, _, serverRecv, err := secure.Accept(h.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	clientSend, _, err = h.Finish(serverPub)
	if err != nil {
		t.Fatal(err)
	}
	return clientSend, serverRecv
}

func TestSealedRoundTrip(t *testing.T) {
	send, recv := ciphers(t)
	var buf bytes.Buffer
	payloads := [][]byte{[]byte("hello"), nil, bytes.Repeat([]byte("x"), 1000)}
	for i, p := range payloads {
		if err := WriteSealed(&buf, send, uint16(1000+i), p); err != nil {
			t.Fatal(err)
		}
	}
	wire := append([]byte(nil), buf.Bytes()...)
	if bytes.Contains(wire, []byte("hello")) {
		t.Fatal("payload visible on the wire")
	}
	// Overhead is exactly the 16-byte tag; the length is the ciphertext size.
	if got, want := len(wire), 3*(4+2+secure.Overhead)+len("hello")+1000; got != want {
		t.Fatalf("wire size = %d, want %d", got, want)
	}
	for i, p := range payloads {
		id, got, err := ReadSealed(&buf, recv, 4096)
		if err != nil || id != uint16(1000+i) || !bytes.Equal(got, p) {
			t.Fatalf("packet %d: id=%d len=%d err=%v", i, id, len(got), err)
		}
	}
}

func TestSealedStreamReassembly(t *testing.T) {
	send, recv := ciphers(t)
	var buf bytes.Buffer
	for i := 0; i < 3; i++ {
		_ = WriteSealed(&buf, send, uint16(i+1), bytes.Repeat([]byte{byte(i)}, 20))
	}
	r := iotest.OneByteReader(&buf)
	for i := 0; i < 3; i++ {
		if id, p, err := ReadSealed(r, recv, 4096); err != nil || id != uint16(i+1) || len(p) != 20 {
			t.Fatalf("packet %d: id=%d len=%d err=%v", i, id, len(p), err)
		}
	}
	if _, _, err := ReadSealed(r, recv, 4096); err != io.EOF {
		t.Fatalf("got %v, want io.EOF", err)
	}
}

func TestSealedRejectsTamperingReplayAndPlaintext(t *testing.T) {
	// Flip one bit of the ciphertext and of the tag. (Changing the length
	// header is covered in package secure, where it is the associated data.)
	for name, offset := range map[string]int{"ciphertext": 4, "tag": 4 + 2 + len("pay 100")} {
		send, recv := ciphers(t) // a fresh pair, so this is the first packet the receiver sees
		var buf bytes.Buffer
		_ = WriteSealed(&buf, send, 1, []byte("pay 100"))
		wire := buf.Bytes()
		wire[offset] ^= 1
		if _, _, err := ReadSealed(bytes.NewReader(wire), recv, 4096); !errors.Is(err, secure.ErrDecrypt) {
			t.Errorf("%s bit flip: got %v, want ErrDecrypt", name, err)
		}
	}

	// A plaintext packet where an encrypted one is expected fails authentication.
	_, recv := ciphers(t)
	var plain bytes.Buffer
	_ = Write(&plain, 1, []byte("not encrypted at all"))
	if _, _, err := ReadSealed(&plain, recv, 4096); err == nil {
		t.Fatal("plaintext packet accepted as encrypted")
	}
}

func TestSealedReplayIsRejected(t *testing.T) {
	send, recv := ciphers(t)
	var buf bytes.Buffer
	_ = WriteSealed(&buf, send, 1, []byte("once"))
	pkt := append([]byte(nil), buf.Bytes()...)
	if _, _, err := ReadSealed(bytes.NewReader(pkt), recv, 4096); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadSealed(bytes.NewReader(pkt), recv, 4096); !errors.Is(err, secure.ErrDecrypt) {
		t.Fatalf("replayed packet: got %v, want ErrDecrypt", err)
	}
}

func TestSealedLimits(t *testing.T) {
	send, recv := ciphers(t)
	// Announced size above the limit is rejected before allocating.
	if _, _, err := ReadSealed(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff}), recv, 100); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("huge length: got %v", err)
	}
	// A body at the limit passes; one byte over does not.
	var buf bytes.Buffer
	_ = WriteSealed(&buf, send, 1, make([]byte, 98)) // 100 bytes of body
	if _, _, err := ReadSealed(bytes.NewReader(buf.Bytes()), recv, 99); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the limit: got %v", err)
	}
	if _, _, err := ReadSealed(bytes.NewReader(buf.Bytes()), recv, 100); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	// Too short to hold a message ID and a tag.
	if _, _, err := ReadSealed(bytes.NewReader([]byte{0, 0, 0, 17, 0}), recv, 4096); !errors.Is(err, ErrBadLength) {
		t.Fatalf("short: got %v", err)
	}
	// An oversized write is refused without consuming a nonce.
	if err := WriteSealed(io.Discard, send, 1, make([]byte, MaxBodySize)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized write: got %v", err)
	}
}

func TestRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, 1013, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	// length = 2 (id) + 5 (payload), then the ID, then the payload.
	want := []byte{0, 0, 0, 7, 0x03, 0xf5, 'h', 'e', 'l', 'l', 'o'}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("wire bytes = %v, want %v", buf.Bytes(), want)
	}
	id, payload, err := Read(&buf, 1024)
	if err != nil || id != 1013 || string(payload) != "hello" {
		t.Fatalf("got id=%d payload=%q err=%v", id, payload, err)
	}
}

func TestEmptyPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, 1010, nil); err != nil {
		t.Fatal(err)
	}
	id, payload, err := Read(&buf, 1024)
	if err != nil || id != 1010 || len(payload) != 0 {
		t.Fatalf("got id=%d payload=%v err=%v", id, payload, err)
	}
}

// TCP may deliver a packet one byte at a time, or several packets at once.
func TestStreamReassembly(t *testing.T) {
	var buf bytes.Buffer
	for i := 0; i < 3; i++ {
		if err := Write(&buf, uint16(100+i), bytes.Repeat([]byte{byte(i)}, i*10)); err != nil {
			t.Fatal(err)
		}
	}
	for name, r := range map[string]io.Reader{
		"one byte at a time": iotest.OneByteReader(bytes.NewReader(buf.Bytes())),
		"coalesced":          bytes.NewReader(buf.Bytes()),
		"data then EOF":      iotest.DataErrReader(bytes.NewReader(buf.Bytes())),
	} {
		for i := 0; i < 3; i++ {
			id, payload, err := Read(r, 1024)
			if err != nil || id != uint16(100+i) || len(payload) != i*10 {
				t.Fatalf("%s: packet %d: id=%d len=%d err=%v", name, i, id, len(payload), err)
			}
		}
		if _, _, err := Read(r, 1024); err != io.EOF {
			t.Fatalf("%s: after last packet got %v, want io.EOF", name, err)
		}
	}
}

func TestLimitsAndMalformedInput(t *testing.T) {
	// Announced size above the limit is rejected before any allocation.
	if _, _, err := Read(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff}), 4096); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("huge length: got %v", err)
	}
	// Exactly at the limit is fine, one above is not.
	var buf bytes.Buffer
	_ = Write(&buf, 1, make([]byte, 98)) // body = 100
	if _, _, err := Read(bytes.NewReader(buf.Bytes()), 100); err != nil {
		t.Fatalf("body at the limit rejected: %v", err)
	}
	if _, _, err := Read(bytes.NewReader(buf.Bytes()), 99); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("body over the limit: got %v", err)
	}
	// A body too short to hold a message ID.
	for _, n := range []byte{0, 1} {
		if _, _, err := Read(bytes.NewReader([]byte{0, 0, 0, n, 0}), 4096); !errors.Is(err, ErrBadLength) {
			t.Fatalf("length %d: got %v", n, err)
		}
	}
	// Connection closed in the middle of a packet.
	if _, _, err := Read(bytes.NewReader([]byte{0, 0, 0, 10, 0, 1, 'x'}), 4096); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated body: got %v", err)
	}
	if _, _, err := Read(bytes.NewReader([]byte{0, 0}), 4096); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated header: got %v", err)
	}
	if _, _, err := Read(bytes.NewReader(nil), 4096); err != io.EOF {
		t.Fatalf("empty stream: got %v, want io.EOF", err)
	}
}

func TestWriteRejectsOversizedPayload(t *testing.T) {
	if err := Write(io.Discard, 1, make([]byte, MaxBodySize)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}
