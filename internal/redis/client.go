// Package redis is a small Redis client: just enough of RESP2 to run simple
// commands (HSET, DEL, SADD, ...) over a few pooled connections. It has no
// dependency outside the standard library.
package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// Config configures a Client.
type Config struct {
	Addr        string // host:port
	Password    string // optional; sent with AUTH after connecting
	DB          int    // logical database, selected after connecting
	PoolSize    int    // idle connections kept for reuse (default 4)
	DialTimeout time.Duration
	// CommandTimeout bounds a command whose context has no deadline.
	CommandTimeout time.Duration
}

func (c *Config) setDefaults() {
	if c.PoolSize <= 0 {
		c.PoolSize = 4
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = 3 * time.Second
	}
	if c.CommandTimeout <= 0 {
		c.CommandTimeout = 5 * time.Second
	}
}

// Error is an error reply from the server (for example "WRONGTYPE ...").
type Error string

func (e Error) Error() string { return "redis: " + string(e) }

// Client is safe for concurrent use.
type Client struct {
	cfg  Config
	pool chan *conn
}

type conn struct {
	nc net.Conn
	br *bufio.Reader
}

func New(cfg Config) *Client {
	cfg.setDefaults()
	return &Client{cfg: cfg, pool: make(chan *conn, cfg.PoolSize)}
}

// Do runs one command and returns its reply: string (simple and bulk
// strings), int64, nil (null bulk), or []any. An error reply is returned as an
// Error. A command that failed on a reused connection is retried once on a
// fresh one, so only use it with commands that are safe to repeat.
func (c *Client) Do(ctx context.Context, args ...string) (any, error) {
	if len(args) == 0 {
		return nil, errors.New("redis: empty command")
	}
	for attempt := 0; ; attempt++ {
		cn, reused, err := c.get(ctx)
		if err != nil {
			return nil, err
		}
		reply, err := c.roundTrip(ctx, cn, args)
		var re Error
		if err == nil || errors.As(err, &re) {
			c.put(cn) // an error reply leaves the connection in a clean state
			return reply, err
		}
		cn.nc.Close()
		if !reused || attempt > 0 || ctx.Err() != nil {
			return nil, err
		}
	}
}

// Ping checks that the server answers.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.Do(ctx, "PING")
	return err
}

// Close closes the idle connections.
func (c *Client) Close() error {
	for {
		select {
		case cn := <-c.pool:
			cn.nc.Close()
		default:
			return nil
		}
	}
}

func (c *Client) get(ctx context.Context) (cn *conn, reused bool, err error) {
	select {
	case cn := <-c.pool:
		return cn, true, nil
	default:
	}
	d := net.Dialer{Timeout: c.cfg.DialTimeout, KeepAlive: 30 * time.Second}
	nc, err := d.DialContext(ctx, "tcp", c.cfg.Addr)
	if err != nil {
		return nil, false, err
	}
	cn = &conn{nc: nc, br: bufio.NewReader(nc)}
	if c.cfg.Password != "" {
		if _, err := c.roundTrip(ctx, cn, []string{"AUTH", c.cfg.Password}); err != nil {
			nc.Close()
			return nil, false, err
		}
	}
	if c.cfg.DB != 0 {
		if _, err := c.roundTrip(ctx, cn, []string{"SELECT", strconv.Itoa(c.cfg.DB)}); err != nil {
			nc.Close()
			return nil, false, err
		}
	}
	return cn, false, nil
}

func (c *Client) put(cn *conn) {
	_ = cn.nc.SetDeadline(time.Time{})
	select {
	case c.pool <- cn:
	default:
		cn.nc.Close()
	}
}

func (c *Client) roundTrip(ctx context.Context, cn *conn, args []string) (any, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(c.cfg.CommandTimeout)
	}
	_ = cn.nc.SetDeadline(deadline)
	if _, err := cn.nc.Write(encode(args)); err != nil {
		return nil, err
	}
	return readReply(cn.br)
}

func encode(args []string) []byte {
	b := make([]byte, 0, 32)
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(args)), 10)
	b = append(b, '\r', '\n')
	for _, a := range args {
		b = append(b, '$')
		b = strconv.AppendInt(b, int64(len(a)), 10)
		b = append(b, '\r', '\n')
		b = append(b, a...)
		b = append(b, '\r', '\n')
	}
	return b
}

const maxBulk = 64 << 20

func readReply(br *bufio.Reader) (any, error) {
	line, err := readLine(br)
	if err != nil {
		return nil, err
	}
	if len(line) == 0 {
		return nil, errors.New("redis: empty reply line")
	}
	body := line[1:]
	switch line[0] {
	case '+':
		return body, nil
	case '-':
		return nil, Error(body)
	case ':':
		n, err := strconv.ParseInt(body, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("redis: bad integer %q", body)
		}
		return n, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 || n > maxBulk {
			return nil, fmt.Errorf("redis: bad bulk length %q", body)
		}
		if n == -1 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 || n > 1<<20 {
			return nil, fmt.Errorf("redis: bad array length %q", body)
		}
		if n == -1 {
			return nil, nil
		}
		out := make([]any, n)
		var firstErr error
		for i := range out {
			v, err := readReply(br)
			var re Error
			if errors.As(err, &re) { // an error element; keep reading the rest
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, firstErr
	}
	return nil, fmt.Errorf("redis: unexpected reply type %q", line[0])
}

func readLine(br *bufio.Reader) (string, error) {
	s, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	if len(s) < 2 || s[len(s)-2] != '\r' {
		return "", errors.New("redis: malformed line")
	}
	return s[:len(s)-2], nil
}
