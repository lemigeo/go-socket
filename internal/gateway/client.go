package gateway

import (
	"bufio"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/packet"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/router"
	"github.com/lemigeo/go-socket/internal/secure"
)

const (
	writeTimeout = 10 * time.Second
	// closeGrace bounds how long a closing connection may linger while its
	// last messages are flushed and the peer's remaining bytes are drained.
	closeGrace = 2 * time.Second
)

// outMsg is one packet waiting to be written to the client.
type outMsg struct {
	id      uint16
	payload []byte
	// enable, when set, makes the writer encrypt every packet after this one
	// with the given cipher. It rides in the queue so the switch happens at an
	// exact point in the packet order: LOGIN_RES goes out in plaintext, and
	// everything queued behind it (WELCOME_RES, ...) is encrypted.
	enable *secure.Cipher
}

// client is one TCP connection. Its reader loop runs on the connection's own
// goroutine and a second goroutine owns all writes.
type client struct {
	id   uint64
	srv  *Server
	conn net.Conn

	// Owned by the reader goroutine. recv is nil until login succeeds; from
	// then on every packet from the client must be encrypted.
	loggedIn bool
	playerID string
	// IAM login only; owned by the reader goroutine like loggedIn.
	iamUser  string    // the IAM account ID (UUID)
	iamToken string    // the newest access token
	orgID    string    // organization the service is used under; may be empty
	lastIAM  time.Time // last lookup a client request caused
	quotaAt  time.Time // when requireQuota last asked IAM, and what it answered
	quotaErr error
	recv     *secure.Cipher

	// mu guards game and gone. game is the game server the session is
	// attached to (from the client's ENTER_GAME_REQ until it leaves or the
	// game server turns it away); gone is set when the connection ends, so a
	// late attach cannot bind a dead session to a game server.
	mu   sync.Mutex
	game *backend
	gone bool
	// usageID is the IAM usage that entering the current game was charged as,
	// 0 when it was free. A game server that turns the player away or ends the
	// game before it began (link.LeaveUnserved) gets it refunded. token is
	// iamToken as the refund, on another goroutine, reads it.
	usageID int64
	tok     string

	send chan outMsg
	done chan struct{} // closed when a graceful close has begun

	once      sync.Once
	closeErr  *pb.ErrorRes // sent after the queue is flushed; may be nil
	hardClose *time.Timer
}

func newClient(srv *Server, conn net.Conn, id uint64) *client {
	return &client{
		id:   id,
		srv:  srv,
		conn: conn,
		send: make(chan outMsg, srv.cfg.SendQueue),
		done: make(chan struct{}),
	}
}

// enqueue hands a packet to the writer goroutine without blocking. A client
// that cannot keep up is disconnected instead of stalling the link that every
// other client shares.
func (c *client) enqueue(id uint16, payload []byte) {
	c.enqueueMsg(outMsg{id: id, payload: payload})
}

func (c *client) enqueueMsg(m outMsg) {
	select {
	case c.send <- m:
	default:
		c.closeWith(&pb.ErrorRes{Code: pb.ErrServerUnavailable, Message: "slow consumer"})
	}
}

func (c *client) sendMsg(id uint16, m pb.Message) {
	c.enqueue(id, pb.MustMarshal(m))
}

// closeWith starts a graceful close: queued packets are flushed, then res (if
// not nil) is sent as a final ErrorRes, then the write side is shut down. The
// connection is dropped after closeGrace at the latest. Only the first call
// has an effect.
func (c *client) closeWith(res *pb.ErrorRes) {
	c.once.Do(func() {
		c.closeErr = res
		close(c.done)
		c.hardClose = time.AfterFunc(closeGrace, func() { c.conn.Close() })
	})
}

// run drives the connection until it ends and then cleans up.
func (c *client) run() {
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		c.writeLoop()
	}()

	c.readLoop()

	c.srv.unregister(c)
	game := c.markGone()
	if c.loggedIn {
		c.srv.lobby.send(link.Frame{Kind: link.KindDisconnect, Session: c.id})
	}
	if game != nil {
		game.send(link.Frame{Kind: link.KindDisconnect, Session: c.id})
	}
	c.closeWith(nil)
	<-writerDone
	c.hardClose.Stop()
	c.conn.Close()
}

// markGone records that the connection ended and returns the game server the
// session was attached to at that point, if any.
func (c *client) markGone() *backend {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gone = true
	g := c.game
	c.game = nil
	return g
}

// gameBackend returns the game server the session is attached to, or nil.
func (c *client) gameBackend() *backend {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.game
}

// attach binds the session to a game server. It fails if the connection has
// ended or the session is attached already.
func (c *client) attach(b *backend) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone || c.game != nil {
		return false
	}
	c.game = b
	return true
}

// detach unbinds the session and returns the game server it was attached to.
func (c *client) detach() *backend {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.game
	c.game = nil
	return g
}

// detachFrom unbinds the session if it is attached to b.
func (c *client) detachFrom(b *backend) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.game != b {
		return false
	}
	c.game = nil
	return true
}

func (c *client) readLoop() {
	cfg := &c.srv.cfg
	br := bufio.NewReaderSize(c.conn, 4<<10)
	lim := newLimiter(cfg.RateLimit, cfg.RateBurst)
	loginBy := time.Now().Add(cfg.LoginTimeout)

	for {
		select {
		case <-c.done:
			c.drain(br)
			return
		default:
		}

		// Before login the deadline is absolute, so trickling bytes cannot
		// keep an unauthenticated connection alive. Afterwards every packet,
		// heartbeats included, pushes it out.
		if c.loggedIn {
			_ = c.conn.SetReadDeadline(time.Now().Add(cfg.IdleTimeout))
		} else {
			_ = c.conn.SetReadDeadline(loginBy)
		}
		var (
			id      uint16
			payload []byte
			err     error
		)
		if c.recv == nil {
			id, payload, err = packet.Read(br, cfg.MaxMessageSize)
		} else {
			id, payload, err = packet.ReadSealed(br, c.recv, cfg.MaxMessageSize)
		}
		if err != nil {
			c.onReadError(err, br)
			return
		}
		if !lim.allow(time.Now()) {
			c.closeWith(&pb.ErrorRes{Code: pb.ErrRateLimited, Message: "rate limit exceeded", RequestId: uint32(id)})
			continue
		}
		if err := c.srv.routes.Dispatch(c, id, payload); err != nil {
			c.reply(id, err)
		}
	}
}

func (c *client) onReadError(err error, br *bufio.Reader) {
	var ne net.Error
	switch {
	case errors.Is(err, packet.ErrTooLarge), errors.Is(err, packet.ErrBadLength):
		c.closeWith(&pb.ErrorRes{Code: pb.ErrBadMessage, Message: "bad packet size"})
	case errors.Is(err, secure.ErrDecrypt):
		// Tampered, replayed, out of order, or sent in plaintext after login.
		c.closeWith(&pb.ErrorRes{Code: pb.ErrBadMessage, Message: "decryption failed"})
	case errors.As(err, &ne) && ne.Timeout():
		if c.loggedIn {
			c.closeWith(&pb.ErrorRes{Code: pb.ErrUnspecified, Message: "idle timeout"})
		} else {
			c.closeWith(&pb.ErrorRes{Code: pb.ErrNotLoggedIn, Message: "login timeout"})
		}
	default:
		c.srv.log.Debug("client read ended", "player", c.playerID, "err", err)
		return // EOF or reset: nobody left to talk to
	}
	c.drain(br)
}

// drain discards what the peer still sends while the final packets are
// flushed. Closing a socket with unread data makes the kernel send a reset,
// which can destroy the error message the client has not read yet.
func (c *client) drain(br *bufio.Reader) {
	_ = c.conn.SetReadDeadline(time.Now().Add(closeGrace))
	_, _ = io.Copy(io.Discard, br)
}

func (c *client) writeLoop() {
	bw := bufio.NewWriterSize(c.conn, 8<<10)
	var sealer *secure.Cipher // owned by this goroutine; nil while the link is plaintext

	// write returns false when the connection is unusable. An oversized packet
	// is a bug in the producer, not a connection error, so it is skipped.
	write := func(m outMsg) bool {
		_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		var err error
		if sealer == nil {
			err = packet.Write(bw, m.id, m.payload)
		} else {
			err = packet.WriteSealed(bw, sealer, m.id, m.payload)
		}
		if err != nil && !errors.Is(err, packet.ErrTooLarge) {
			c.conn.Close() // unblocks the reader
			return false
		}
		if m.enable != nil {
			sealer = m.enable // everything after this packet is encrypted
		}
		return true
	}
	writeRaw := func(id uint16, payload []byte) bool { return write(outMsg{id: id, payload: payload}) }
	flush := func() bool {
		_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		if err := bw.Flush(); err != nil {
			c.conn.Close()
			return false
		}
		return true
	}

	for {
		select {
		case m := <-c.send:
			if !write(m) {
				return
			}
			// Batch whatever is already queued into the same flush.
		batch:
			for {
				select {
				case m = <-c.send:
					if !write(m) {
						return
					}
				default:
					break batch
				}
			}
			if !flush() {
				return
			}
		case <-c.done:
			// Flush what is queued (for example a final reply), then the
			// closing error, then half-close so the peer sees EOF after
			// reading everything.
			for {
				select {
				case m := <-c.send:
					if !write(m) {
						return
					}
					continue
				default:
				}
				break
			}
			if c.closeErr != nil && !writeRaw(pb.MsgErrorRes, pb.MustMarshal(c.closeErr)) {
				return
			}
			if !flush() {
				return
			}
			if tc, ok := c.conn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
			return
		}
	}
}

// limiter is a token bucket. It is used by a single goroutine only.
type limiter struct {
	rate, burst float64
	tokens      float64
	last        time.Time
}

func newLimiter(rate float64, burst int) *limiter {
	return &limiter{rate: rate, burst: float64(burst), tokens: float64(burst)}
}

func (l *limiter) allow(now time.Time) bool {
	if !l.last.IsZero() {
		l.tokens += now.Sub(l.last).Seconds() * l.rate
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// gwError is a handler error meant for the client. A fatal one ends the
// connection after the error has been delivered.
type gwError struct {
	code  pb.ErrorCode
	msg   string
	fatal bool
	retry uint32 // ERR_QUOTA_EXCEEDED: seconds until the request would be allowed
}

func (e *gwError) Error() string { return e.code.String() + ": " + e.msg }

func failFatal(code pb.ErrorCode, msg string) error {
	return &gwError{code: code, msg: msg, fatal: true}
}

// fail is an error the client is told about; the connection stays open.
func fail(code pb.ErrorCode, msg string) error { return &gwError{code: code, msg: msg} }

// failUnknown is the answer to a message this gateway does not handle.
func failUnknown() error { return router.ErrUnknownMessage }

// reply turns a handler error into an ErrorRes for the client.
func (c *client) reply(id uint16, err error) {
	res := &pb.ErrorRes{RequestId: uint32(id)}
	fatal := false
	var ge *gwError
	switch {
	case errors.As(err, &ge):
		res.Code, res.Message, fatal, res.RetryAfterSeconds = ge.code, ge.msg, ge.fatal, ge.retry
	case errors.Is(err, router.ErrBadPayload):
		res.Code, res.Message = pb.ErrBadMessage, "malformed payload"
	case errors.Is(err, router.ErrUnknownMessage):
		res.Code, res.Message = pb.ErrUnknownMessage, "unknown message id "+pb.MsgName(id)
	default:
		c.srv.log.Error("handler failed", "msg", pb.MsgName(id), "player", c.playerID, "err", err)
		res.Code, res.Message = pb.ErrInternal, "internal error"
	}
	if fatal {
		c.closeWith(res)
		return
	}
	c.sendMsg(pb.MsgErrorRes, res)
}

// setToken stores the newest access token. Only the reader goroutine calls it.
func (c *client) setToken(t string) {
	c.mu.Lock()
	c.tok = t
	c.mu.Unlock()
	c.iamToken = t
}

// token returns the newest access token; safe from any goroutine.
func (c *client) token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tok
}

// setUsage records what entering the current game was charged as.
func (c *client) setUsage(id int64) {
	c.mu.Lock()
	c.usageID = id
	c.mu.Unlock()
}

// takeUsage returns the recorded charge and forgets it.
func (c *client) takeUsage() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.usageID
	c.usageID = 0
	return id
}
