package packet

import (
	"bytes"
	"testing"

	"github.com/lemigeo/go-socket/internal/secure"
)

// Hostile bytes must never panic the reader or make it allocate beyond the limit.
func FuzzRead(f *testing.F) {
	f.Add([]byte{0, 0, 0, 7, 3, 245, 'h', 'e', 'l', 'l', 'o'})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0, 0, 0, 1, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		id, payload, err := Read(bytes.NewReader(data), 1024)
		if err == nil && len(payload) > 1024 {
			t.Fatalf("payload of %d bytes exceeds the limit (id %d)", len(payload), id)
		}
	})
}

// Arbitrary bytes are (with overwhelming probability) not valid ciphertext;
// the reader has to reject them cleanly rather than panic or accept them.
func FuzzReadSealed(f *testing.F) {
	h, err := secure.NewHandshake()
	if err != nil {
		f.Fatal(err)
	}
	serverPub, _, recv, err := secure.Accept(h.PublicKey())
	if err != nil {
		f.Fatal(err)
	}
	send, _, err := h.Finish(serverPub)
	if err != nil {
		f.Fatal(err)
	}
	var valid bytes.Buffer
	_ = WriteSealed(&valid, send, 1013, []byte("hello"))
	f.Add(valid.Bytes())
	f.Add([]byte{0, 0, 0, 18, 0})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})

	f.Fuzz(func(t *testing.T, data []byte) {
		id, payload, err := ReadSealed(bytes.NewReader(data), recv, 1024)
		if err == nil {
			// Only the seeded valid packet may decrypt, and only once: the
			// counter has moved on afterwards.
			if id != 1013 || string(payload) != "hello" {
				t.Fatalf("accepted forged packet: id=%d payload=%q", id, payload)
			}
		}
	})
}

// Whatever is written can be read back, for any ID and payload.
func FuzzSealedRoundTrip(f *testing.F) {
	f.Add(uint16(1), []byte("x"))
	f.Add(uint16(65535), []byte{})
	f.Fuzz(func(t *testing.T, id uint16, payload []byte) {
		if len(payload) > 2000 {
			return
		}
		h, err := secure.NewHandshake()
		if err != nil {
			t.Fatal(err)
		}
		serverPub, _, recv, err := secure.Accept(h.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		send, _, err := h.Finish(serverPub)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := WriteSealed(&buf, send, id, payload); err != nil {
			t.Fatal(err)
		}
		gotID, got, err := ReadSealed(&buf, recv, 4096)
		if err != nil || gotID != id || !bytes.Equal(got, payload) {
			t.Fatalf("round trip: id=%d/%d payload=%x/%x err=%v", gotID, id, got, payload, err)
		}
	})
}
