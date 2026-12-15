// Package wsconn lets a browser use the gateway. Browsers cannot open TCP
// sockets, so they connect with a WebSocket instead (RFC 6455). Upgrade turns
// the HTTP request into a net.Conn that carries the same byte stream as a TCP
// connection: every binary message holds one or more client packets, and every
// packet the gateway writes goes out as one binary message. The gateway then
// treats it like any other connection, including login and encryption.
//
// Only what the gateway needs is implemented: binary messages (also split into
// fragments), ping/pong and close. Text messages and extensions are refused.
package wsconn

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// maxFrame bounds one message from the browser. The gateway's own packet limit
// is far smaller; this only keeps a hostile peer from making us buffer a lot.
const maxMessage = 1 << 20

var (
	errText     = errors.New("wsconn: text messages are not supported")
	errProtocol = errors.New("wsconn: protocol error")
)

// Upgrade completes the WebSocket handshake on w and returns the connection.
// origins lists the allowed values of the Origin header ("*" allows any); a
// request without Origin (not from a browser) is always allowed. On failure the
// HTTP error has been written already.
func Upgrade(w http.ResponseWriter, r *http.Request, origins []string) (net.Conn, error) {
	fail := func(code int, msg string) (net.Conn, error) {
		http.Error(w, msg, code)
		return nil, errors.New("wsconn: " + msg)
	}
	if r.Method != http.MethodGet {
		return fail(http.StatusMethodNotAllowed, "GET required")
	}
	if !headerHas(r.Header, "Connection", "upgrade") || !headerHas(r.Header, "Upgrade", "websocket") {
		return fail(http.StatusBadRequest, "not a WebSocket upgrade")
	}
	if r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		return fail(http.StatusBadRequest, "unsupported WebSocket version")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 16 {
		return fail(http.StatusBadRequest, "bad Sec-WebSocket-Key")
	}
	if !OriginAllowed(r, origins) {
		return fail(http.StatusForbidden, "origin not allowed")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return fail(http.StatusInternalServerError, "cannot hijack the connection")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(key + guid))
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n"
	if headerHas(r.Header, "Sec-WebSocket-Protocol", "game") {
		resp += "Sec-WebSocket-Protocol: game\r\n"
	}
	resp += "\r\n"
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte(resp)); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	// brw.Reader may already hold bytes the client sent after its request.
	return &Conn{Conn: conn, br: brw.Reader}, nil
}

// OriginAllowed reports whether the request's Origin is accepted. No Origin
// header means the client is not a browser. Otherwise the origin must be in the
// list, or its host must equal the request's Host when the list is empty.
func OriginAllowed(r *http.Request, origins []string) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	for _, a := range origins {
		if a == "*" || strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(o, "/")) {
			return true
		}
	}
	if len(origins) > 0 {
		return false
	}
	u, err := url.Parse(o)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func headerHas(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// Conn is a WebSocket seen as a byte stream. Read must be used from one
// goroutine and Write may be used from several (they are serialized).
type Conn struct {
	net.Conn
	br *bufio.Reader

	rbuf  []byte // rest of the current message
	rerr  error  // sticky read error
	frag  []byte // message being assembled from fragments
	inMsg bool   // a fragmented message is in progress

	client bool // the dialing side: frames it sends are masked, frames it reads are not

	wmu    sync.Mutex
	closed bool
}

// Dial connects to a gateway's WebSocket listener the way a browser does. It
// is for tests and the test client; origin may be empty.
func Dial(addr, path, origin string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(raw[:])
	req := "GET " + path + " HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + key + "\r\n"
	if origin != "" {
		req += "Origin: " + origin + "\r\n"
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(req + "\r\n")); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	sum := sha1.Sum([]byte(key + guid))
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		conn.Close()
		return nil, fmt.Errorf("wsconn: handshake refused: %s", resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	return &Conn{Conn: conn, br: br, client: true}, nil
}

// Read returns the bytes of the binary messages, one after another.
func (c *Conn) Read(p []byte) (int, error) {
	for len(c.rbuf) == 0 {
		if c.rerr != nil {
			return 0, c.rerr
		}
		msg, err := c.nextMessage()
		if err != nil {
			c.rerr = err
			continue
		}
		c.rbuf = msg
	}
	n := copy(p, c.rbuf)
	c.rbuf = c.rbuf[n:]
	return n, nil
}

func (c *Conn) nextMessage() ([]byte, error) {
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch op {
		case opPing:
			if err := c.writeFrame(opPong, payload); err != nil {
				return nil, err
			}
		case opPong:
		case opClose:
			_ = c.writeFrame(opClose, payload[:min(len(payload), 2)]) // echo the status code
			return nil, io.EOF
		case opText:
			return nil, errText
		case opBinary, opContinuation:
			if (op == opBinary) == c.inMsg { // a new message inside one, or a continuation without start
				return nil, errProtocol
			}
			if len(c.frag)+len(payload) > maxMessage {
				return nil, errors.New("wsconn: message too large")
			}
			c.frag = append(c.frag, payload...)
			c.inMsg = !fin
			if fin {
				msg := c.frag
				c.frag = nil
				if len(msg) == 0 {
					continue
				}
				return msg, nil
			}
		default:
			return nil, errProtocol
		}
	}
}

// readFrame reads one frame. Frames from a client must be masked.
func (c *Conn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(c.br, h[:]); err != nil {
		return
	}
	fin = h[0]&0x80 != 0
	if h[0]&0x70 != 0 { // reserved bits: no extension was negotiated
		err = errProtocol
		return
	}
	op = h[0] & 0x0F
	masked := h[1]&0x80 != 0
	if masked == c.client { // clients must mask, servers must not
		err = errProtocol
		return
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(c.br, b[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if n > maxMessage || (op >= opClose && (n > 125 || !fin)) {
		err = errProtocol
		return
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return
}

// Write sends p as one binary message.
func (c *Conn) Write(p []byte) (int, error) {
	if err := c.writeFrame(opBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *Conn) writeFrame(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	hdr := make([]byte, 0, 14)
	hdr = append(hdr, 0x80|op)
	var maskBit byte
	if c.client {
		maskBit = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, maskBit|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, maskBit|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, maskBit|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	body := payload
	if c.client {
		var mask [4]byte
		if _, err := rand.Read(mask[:]); err != nil {
			return err
		}
		hdr = append(hdr, mask[:]...)
		body = make([]byte, len(payload))
		for i, b := range payload {
			body[i] = b ^ mask[i&3]
		}
	}
	// One Write so a header and its payload never interleave with another frame.
	_, err := c.Conn.Write(append(hdr, body...))
	return err
}

// Close sends a close frame (best effort) and closes the connection.
func (c *Conn) Close() error {
	c.wmu.Lock()
	if !c.closed {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(time.Second))
		if c.client {
			_, _ = c.Conn.Write([]byte{0x80 | opClose, 0x80 | 2, 0, 0, 0, 0, 0x03, 0xE8}) // zero mask
		} else {
			_, _ = c.Conn.Write([]byte{0x80 | opClose, 2, 0x03, 0xE8}) // 1000 normal closure
		}
		c.closed = true
	}
	c.wmu.Unlock()
	return c.Conn.Close()
}
