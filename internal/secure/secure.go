// Package secure provides the per-connection message encryption:
//
//   - Key exchange: ephemeral X25519 (Diffie-Hellman) on both sides, so every
//     connection gets fresh keys and a later key leak does not expose old
//     traffic (forward secrecy). One scalar multiplication per side, once per
//     connection.
//   - Key derivation: HKDF-SHA256 over the shared secret, salted with both
//     public keys, giving one AES-128 key per direction.
//   - Per-packet cost: AES-128-GCM, which Go runs on the CPU's AES and
//     carry-less multiply instructions. The 96-bit nonce is a packet counter
//     that is never sent: TCP delivers bytes reliably and in order, so both
//     sides count the same packets. The only overhead on the wire is the
//     16-byte authentication tag.
//
// What this does NOT do: the exchange is not authenticated, so an attacker
// who can modify traffic in transit (rather than just read it) can sit in the
// middle. See the README for how to close that gap.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math"
)

const (
	// PublicKeySize is the size of an X25519 public key.
	PublicKeySize = 32
	// KeySize is the AES key size; AES-128 is the cheaper option and
	// plenty for session traffic.
	KeySize = 16
	// Overhead is what encryption adds to every packet (the GCM tag).
	Overhead = 16

	nonceSize = 12
)

var (
	// ErrDecrypt means a packet failed authentication: it was corrupted,
	// tampered with, replayed, reordered or encrypted with another key.
	ErrDecrypt = errors.New("secure: message authentication failed")
	// ErrBadPublicKey means a peer's public key is malformed or unusable.
	ErrBadPublicKey = errors.New("secure: invalid public key")
	// ErrExhausted means the nonce counter is used up. The connection must
	// be re-established; it takes 2^64 packets to get here.
	ErrExhausted = errors.New("secure: nonce counter exhausted")
)

// Cipher encrypts or decrypts one direction of a connection. It is NOT safe
// for concurrent use: the sender's goroutine owns the sending Cipher and the
// receiver's goroutine owns the receiving one.
type Cipher struct {
	aead    cipher.AEAD
	counter uint64
	nonce   [nonceSize]byte
}

func newCipher(key []byte) (*Cipher, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

// nextNonce returns the nonce for the next packet. It does not advance the
// counter; call advance once the packet has been used.
func (c *Cipher) nextNonce() ([]byte, error) {
	if c.counter == math.MaxUint64 {
		return nil, ErrExhausted
	}
	// The first 4 bytes stay zero: each direction has its own key, so the
	// counter alone keeps (key, nonce) pairs unique.
	n := c.counter
	for i := nonceSize - 1; i >= nonceSize-8; i-- {
		c.nonce[i] = byte(n)
		n >>= 8
	}
	return c.nonce[:], nil
}

// Seal encrypts and authenticates plaintext, appends the result to dst and
// returns it. aad is authenticated but not encrypted (the packet length
// header). To encrypt in place, pass plaintext[:0] as dst with enough
// capacity for Overhead more bytes.
func (c *Cipher) Seal(dst, plaintext, aad []byte) ([]byte, error) {
	nonce, err := c.nextNonce()
	if err != nil {
		return nil, err
	}
	c.counter++
	return c.aead.Seal(dst, nonce, plaintext, aad), nil
}

// Open verifies and decrypts ciphertext, appends the plaintext to dst and
// returns it. To decrypt in place, pass ciphertext[:0] as dst. The counter
// only advances on success, but a failed packet means the stream is no longer
// trustworthy, so callers drop the connection.
func (c *Cipher) Open(dst, ciphertext, aad []byte) ([]byte, error) {
	nonce, err := c.nextNonce()
	if err != nil {
		return nil, err
	}
	out, err := c.aead.Open(dst, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrDecrypt
	}
	c.counter++
	return out, nil
}

// Handshake is the client side of the key exchange. Create one per
// connection, send PublicKey() in LoginReq, and call Finish with the server's
// key from LoginRes.
type Handshake struct {
	priv *ecdh.PrivateKey
}

// NewHandshake generates a fresh ephemeral key pair.
func NewHandshake() (*Handshake, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Handshake{priv: priv}, nil
}

// PublicKey returns the 32-byte public key to send to the server.
func (h *Handshake) PublicKey() []byte { return h.priv.PublicKey().Bytes() }

// Finish completes the exchange on the client. send encrypts what the client
// sends; recv decrypts what the server sends.
func (h *Handshake) Finish(serverPub []byte) (send, recv *Cipher, err error) {
	shared, err := sharedSecret(h.priv, serverPub)
	if err != nil {
		return nil, nil, err
	}
	c2s, s2c, err := deriveCiphers(shared, h.PublicKey(), serverPub)
	if err != nil {
		return nil, nil, err
	}
	return c2s, s2c, nil
}

// Accept is the server side: it takes the client's public key, generates an
// ephemeral key pair and returns the server's public key to send back plus
// the two ciphers. send encrypts what the server sends; recv decrypts what
// the client sends.
func Accept(clientPub []byte) (serverPub []byte, send, recv *Cipher, err error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	shared, err := sharedSecret(priv, clientPub)
	if err != nil {
		return nil, nil, nil, err
	}
	serverPub = priv.PublicKey().Bytes()
	c2s, s2c, err := deriveCiphers(shared, clientPub, serverPub)
	if err != nil {
		return nil, nil, nil, err
	}
	return serverPub, s2c, c2s, nil
}

// sharedSecret rejects malformed keys and the low-order points that would
// force an all-zero secret (crypto/ecdh reports the latter as an error).
func sharedSecret(priv *ecdh.PrivateKey, peerPub []byte) ([]byte, error) {
	if len(peerPub) != PublicKeySize {
		return nil, ErrBadPublicKey
	}
	pub, err := ecdh.X25519().NewPublicKey(peerPub)
	if err != nil {
		return nil, ErrBadPublicKey
	}
	shared, err := priv.ECDH(pub)
	if err != nil {
		return nil, ErrBadPublicKey
	}
	return shared, nil
}

// deriveCiphers turns the shared secret into the two directional ciphers.
// Both public keys go into the salt, so the keys are bound to this exact
// exchange.
func deriveCiphers(shared, clientPub, serverPub []byte) (c2s, s2c *Cipher, err error) {
	salt := append(append([]byte(nil), clientPub...), serverPub...)
	prk := hkdfExtract(salt, shared)
	if c2s, err = newCipher(hkdfExpand(prk, []byte("go-socket v1 client->server"), KeySize)); err != nil {
		return nil, nil, err
	}
	if s2c, err = newCipher(hkdfExpand(prk, []byte("go-socket v1 server->client"), KeySize)); err != nil {
		return nil, nil, err
	}
	return c2s, s2c, nil
}

// HKDF (RFC 5869) with HMAC-SHA256, written out because crypto/hkdf only
// exists in the standard library from Go 1.24 on.

func hkdfExtract(salt, ikm []byte) []byte {
	m := hmac.New(sha256.New, salt)
	m.Write(ikm)
	return m.Sum(nil)
}

func hkdfExpand(prk, info []byte, length int) []byte {
	if length > 255*sha256.Size {
		panic("secure: hkdf output too long")
	}
	var out, prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		m := hmac.New(sha256.New, prk)
		m.Write(prev)
		m.Write(info)
		m.Write([]byte{counter})
		prev = m.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}
