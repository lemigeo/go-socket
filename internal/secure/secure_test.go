package secure

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math"
	"testing"
)

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 5869, appendix A.1.
func TestHKDFMatchesRFC5869(t *testing.T) {
	ikm := bytes.Repeat([]byte{0x0b}, 22)
	salt := mustHex(t, "000102030405060708090a0b0c")
	info := mustHex(t, "f0f1f2f3f4f5f6f7f8f9")

	prk := hkdfExtract(salt, ikm)
	if got, want := hex.EncodeToString(prk), "077709362c2e32df0ddc3f0dc47bba6390b6c73bb50f9c3122ec844ad7c2b3e5"; got != want {
		t.Fatalf("PRK = %s, want %s", got, want)
	}
	okm := hkdfExpand(prk, info, 42)
	if got, want := hex.EncodeToString(okm), "3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865"; got != want {
		t.Fatalf("OKM = %s, want %s", got, want)
	}
}

// handshake runs both sides and returns (client send, client recv, server
// send, server recv).
func handshake(t testing.TB) (cs, cr, ss, sr *Cipher) {
	t.Helper()
	h, err := NewHandshake()
	if err != nil {
		t.Fatal(err)
	}
	serverPub, ss, sr, err := Accept(h.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	cs, cr, err = h.Finish(serverPub)
	if err != nil {
		t.Fatal(err)
	}
	return cs, cr, ss, sr
}

func TestBothDirectionsRoundTrip(t *testing.T) {
	cs, cr, ss, sr := handshake(t)
	aad := []byte{0, 0, 0, 21}

	for i := 0; i < 5; i++ {
		msg := []byte("client says hello")
		ct, err := cs.Seal(nil, msg, aad)
		if err != nil {
			t.Fatal(err)
		}
		if len(ct) != len(msg)+Overhead {
			t.Fatalf("ciphertext is %d bytes, want %d", len(ct), len(msg)+Overhead)
		}
		if bytes.Contains(ct, msg) {
			t.Fatal("plaintext visible in ciphertext")
		}
		pt, err := sr.Open(nil, ct, aad)
		if err != nil || !bytes.Equal(pt, msg) {
			t.Fatalf("server open: %q, %v", pt, err)
		}

		reply := []byte("server says hi")
		ct, _ = ss.Seal(nil, reply, aad)
		if pt, err = cr.Open(nil, ct, aad); err != nil || !bytes.Equal(pt, reply) {
			t.Fatalf("client open: %q, %v", pt, err)
		}
	}
}

// The two directions use different keys, so a packet cannot be reflected
// back to its sender.
func TestDirectionsUseDifferentKeys(t *testing.T) {
	cs, cr, ss, sr := handshake(t)
	_, _ = cr, sr
	a, _ := cs.Seal(nil, []byte("same plaintext"), nil)
	b, _ := ss.Seal(nil, []byte("same plaintext"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("both directions encrypt identically (same key and nonce)")
	}
	// Reflection: the client's own packet fed back to its receiver.
	if _, err := cr.Open(nil, a, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("reflected packet accepted: %v", err)
	}
}

func TestEveryConnectionGetsFreshKeys(t *testing.T) {
	cs1, _, _, _ := handshake(t)
	cs2, _, _, _ := handshake(t)
	a, _ := cs1.Seal(nil, []byte("x"), nil)
	b, _ := cs2.Seal(nil, []byte("x"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("two connections derived the same key")
	}
}

func TestTamperingIsDetected(t *testing.T) {
	aad := []byte{0, 0, 0, 20}
	flip := map[string]func(ct, aad []byte) ([]byte, []byte){
		"ciphertext bit": func(ct, aad []byte) ([]byte, []byte) { ct[0] ^= 1; return ct, aad },
		"tag bit":        func(ct, aad []byte) ([]byte, []byte) { ct[len(ct)-1] ^= 1; return ct, aad },
		"length header":  func(ct, aad []byte) ([]byte, []byte) { aad[3]++; return ct, aad },
		"truncated":      func(ct, aad []byte) ([]byte, []byte) { return ct[:len(ct)-1], aad },
	}
	for name, mutate := range flip {
		cs, _, _, sr := handshake(t)
		ct, _ := cs.Seal(nil, []byte("pay 100 gold"), append([]byte(nil), aad...))
		ct, a := mutate(ct, append([]byte(nil), aad...))
		if _, err := sr.Open(nil, ct, a); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: got %v, want ErrDecrypt", name, err)
		}
	}
}

// Packets must be accepted exactly once and in order; this is what makes the
// unsent counter nonce safe.
func TestReplayAndReorderAreRejected(t *testing.T) {
	cs, _, _, sr := handshake(t)
	first, _ := cs.Seal(nil, []byte("one"), nil)
	second, _ := cs.Seal(nil, []byte("two"), nil)

	if _, err := sr.Open(nil, second, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("out-of-order packet accepted: %v", err)
	}
	// A rejected packet does not consume a counter value.
	if pt, err := sr.Open(nil, first, nil); err != nil || string(pt) != "one" {
		t.Fatalf("first: %q, %v", pt, err)
	}
	if _, err := sr.Open(nil, first, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("replayed packet accepted: %v", err)
	}
	if pt, err := sr.Open(nil, second, nil); err != nil || string(pt) != "two" {
		t.Fatalf("second: %q, %v", pt, err)
	}
}

func TestInPlace(t *testing.T) {
	cs, _, _, sr := handshake(t)
	buf := make([]byte, 0, 64)
	buf = append(buf, "in place"...)
	ct, err := cs.Seal(buf[:0], buf, nil)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := sr.Open(ct[:0], ct, nil)
	if err != nil || string(pt) != "in place" {
		t.Fatalf("got %q, %v", pt, err)
	}
}

func TestBadPublicKeys(t *testing.T) {
	h, _ := NewHandshake()
	for name, key := range map[string][]byte{
		"empty":     nil,
		"too short": make([]byte, 31),
		"too long":  make([]byte, 33),
		"all zero":  make([]byte, 32), // low-order point: would yield an all-zero secret
	} {
		if _, _, _, err := Accept(key); !errors.Is(err, ErrBadPublicKey) {
			t.Errorf("Accept(%s): got %v", name, err)
		}
		if _, _, err := h.Finish(key); !errors.Is(err, ErrBadPublicKey) {
			t.Errorf("Finish(%s): got %v", name, err)
		}
	}
}

func TestNonceExhaustion(t *testing.T) {
	cs, _, _, _ := handshake(t)
	cs.counter = math.MaxUint64
	if _, err := cs.Seal(nil, []byte("x"), nil); !errors.Is(err, ErrExhausted) {
		t.Fatalf("got %v, want ErrExhausted", err)
	}
}

func BenchmarkSealOpen(b *testing.B) {
	for _, size := range []int{64, 512, 4096} {
		b.Run(hex.EncodeToString([]byte{byte(size >> 8), byte(size)}), func(b *testing.B) {
			cs, _, _, sr := handshake(b)
			msg := make([]byte, size)
			buf := make([]byte, 0, size+Overhead)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ct, _ := cs.Seal(buf[:0], msg, nil)
				if _, err := sr.Open(ct[:0], ct, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkHandshake(b *testing.B) {
	for i := 0; i < b.N; i++ {
		handshake(b)
	}
}
