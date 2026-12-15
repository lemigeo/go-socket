package wsconn

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// dial opens a WebSocket to an httptest server whose handler echoes the bytes it reads.
func dial(t *testing.T, origin string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			if err != nil {
				return
			}
			if _, err := c.Write(buf[:n]); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	req := "GET /ws HTTP/1.1\r\nHost: " + srv.Listener.Addr().String() + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + key + "\r\n"
	if origin != "" {
		req += "Origin: " + origin + "\r\n"
	}
	conn.Write([]byte(req + "\r\n"))
	br := bufio.NewReader(conn)
	status, _ := br.ReadString('\n')
	return conn, br, status + key
}

func maskedFrame(fin bool, op byte, payload []byte) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	f := []byte{b0}
	switch n := len(payload); {
	case n < 126:
		f = append(f, 0x80|byte(n))
	default:
		f = append(f, 0x80|126, byte(n>>8), byte(n))
	}
	mask := []byte{1, 2, 3, 4}
	f = append(f, mask...)
	for i, c := range payload {
		f = append(f, c^mask[i&3])
	}
	return f
}

func readServerFrame(t *testing.T, br *bufio.Reader) (byte, []byte) {
	t.Helper()
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		t.Fatal(err)
	}
	n := int(h[1] & 0x7F)
	if n == 126 {
		var b [2]byte
		io.ReadFull(br, b[:])
		n = int(binary.BigEndian.Uint16(b[:]))
	}
	p := make([]byte, n)
	io.ReadFull(br, p)
	return h[0] & 0x0F, p
}

func TestHandshakeAndEcho(t *testing.T) {
	conn, br, st := dial(t, "")
	if !strings.Contains(st, "101") {
		t.Fatalf("status %q", st)
	}
	// Skip the response headers and check the accept value.
	var accept string
	for {
		l, _ := br.ReadString('\n')
		if strings.HasPrefix(l, "Sec-WebSocket-Accept:") {
			accept = strings.TrimSpace(strings.TrimPrefix(l, "Sec-WebSocket-Accept:"))
		}
		if l == "\r\n" {
			break
		}
	}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	sum := sha1.Sum([]byte(key + guid))
	if accept != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("accept %q", accept)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	// A message split into fragments, with a ping in between, comes back whole.
	conn.Write(maskedFrame(false, opBinary, []byte("hel")))
	conn.Write(maskedFrame(true, opPing, []byte("p")))
	conn.Write(maskedFrame(true, opContinuation, []byte("lo")))
	if op, p := readServerFrame(t, br); op != opPong || string(p) != "p" {
		t.Fatalf("pong: %d %q", op, p)
	}
	if op, p := readServerFrame(t, br); op != opBinary || string(p) != "hello" {
		t.Fatalf("echo: %d %q", op, p)
	}
	// A 300-byte message uses the 16-bit length.
	big := bytes.Repeat([]byte{7}, 300)
	conn.Write(maskedFrame(true, opBinary, big))
	if op, p := readServerFrame(t, br); op != opBinary || !bytes.Equal(p, big) {
		t.Fatalf("big: %d %d bytes", op, len(p))
	}
	// Close is answered with a close frame.
	conn.Write(maskedFrame(true, opClose, []byte{0x03, 0xE8}))
	if op, _ := readServerFrame(t, br); op != opClose {
		t.Fatalf("op %d", op)
	}
}

func TestRejects(t *testing.T) {
	// Unmasked client frames and text messages end the connection.
	for name, frame := range map[string][]byte{
		"unmasked": {0x82, 0x01, 'x'},
		"text":     maskedFrame(true, opText, []byte("hi")),
	} {
		conn, br, _ := dial(t, "")
		for {
			if l, _ := br.ReadString('\n'); l == "\r\n" {
				break
			}
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		conn.Write(frame)
		if _, err := io.ReadAll(br); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOriginAllowed(t *testing.T) {
	r := func(origin, host string) *http.Request {
		q := httptest.NewRequest("GET", "/ws", nil)
		q.Host = host
		if origin != "" {
			q.Header.Set("Origin", origin)
		}
		return q
	}
	cases := []struct {
		origin, host string
		list         []string
		want         bool
	}{
		{"", "gw:7001", nil, true},
		{"http://gw:7001", "gw:7001", nil, true},
		{"http://evil.example", "gw:7001", nil, false},
		{"http://app.example", "gw:7001", []string{"http://app.example/"}, true},
		{"http://evil.example", "gw:7001", []string{"http://app.example"}, false},
		{"http://anything", "gw:7001", []string{"*"}, true},
	}
	for _, c := range cases {
		if got := OriginAllowed(r(c.origin, c.host), c.list); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}
