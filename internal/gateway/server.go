// Package gateway terminates client TCP connections, authenticates them and
// relays game messages to the game server over a single framed TCP link.
//
// Clients speak length-prefixed protobuf packets (see package packet). The
// gateway dispatches them by message ID: IDs below 1000 (login, heartbeat)
// are handled here, everything else is forwarded to the game server without
// being decoded. A successful login also performs the key exchange: from the
// packet after LOGIN_RES on, everything between client and gateway is
// encrypted (package secure); the link to the game server stays plaintext.
package gateway

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/packet"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/router"
	"github.com/lemigeo/go-socket/internal/secure"
)

// Config configures the gateway. Zero values select defaults, except Auth and
// BackendAddr which are required.
type Config struct {
	ListenAddr  string // public address for clients
	BackendAddr string // game server address
	Auth        Authenticator

	MaxMessageSize int           // largest client packet body (msg_id + payload) in bytes
	LoginTimeout   time.Duration // time a new connection has to log in
	IdleTimeout    time.Duration // silence after which a logged-in client is dropped
	RateLimit      float64       // sustained client messages per second
	RateBurst      int
	SendQueue      int // packets buffered per client before it is dropped as too slow
	MaxClients     int
	LinkQueue      int

	Logger *slog.Logger
}

func (c *Config) setDefaults() {
	if c.ListenAddr == "" {
		c.ListenAddr = ":7000"
	}
	if c.MaxMessageSize <= 0 {
		c.MaxMessageSize = 4 << 10
	}
	if c.LoginTimeout <= 0 {
		c.LoginTimeout = 10 * time.Second
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 60 * time.Second
	}
	if c.RateLimit <= 0 {
		c.RateLimit = 30
	}
	if c.RateBurst <= 0 {
		c.RateBurst = 60
	}
	if c.SendQueue <= 0 {
		c.SendQueue = 64
	}
	if c.MaxClients <= 0 {
		c.MaxClients = 10000
	}
	if c.LinkQueue <= 0 {
		c.LinkQueue = 4096
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// Server is the gateway.
type Server struct {
	cfg     Config
	log     *slog.Logger
	ln      net.Listener
	backend *backend
	routes  *router.Router[*client]

	nextID atomic.Uint64

	mu      sync.Mutex
	clients map[uint64]*client
	wg      sync.WaitGroup
}

func New(cfg Config) *Server {
	cfg.setDefaults()
	s := &Server{
		cfg:     cfg,
		log:     cfg.Logger,
		clients: make(map[uint64]*client),
		routes:  router.New[*client](),
	}
	s.backend = &backend{
		addr:    cfg.BackendAddr,
		queue:   cfg.LinkQueue,
		log:     cfg.Logger,
		onFrame: s.dispatch,
		onDown:  s.closeAllClients,
	}

	// Message ID -> handler. Before login only LoginReq gets through.
	s.routes.Use(requireLogin)
	s.routes.Handle(pb.MsgLoginReq, router.Typed(s.handleLogin))
	s.routes.Handle(pb.MsgHeartbeatReq, router.Typed(s.handleHeartbeat))
	s.routes.Fallback(s.forward)
	return s
}

// requireLogin rejects everything but LoginReq until the client has logged in.
func requireLogin(next router.Handler[*client]) router.Handler[*client] {
	return func(c *client, m router.Msg) error {
		if !c.loggedIn && m.ID != pb.MsgLoginReq {
			return failFatal(pb.ErrNotLoggedIn, "log in first")
		}
		return next(c, m)
	}
}

func (s *Server) handleLogin(c *client, req *pb.LoginReq) error {
	if c.loggedIn {
		return failFatal(pb.ErrAlreadyLoggedIn, "already logged in")
	}
	playerID, err := s.cfg.Auth.Authenticate(req.Token)
	if err != nil {
		return failFatal(pb.ErrUnauthorized, "authentication failed")
	}

	// Key exchange. The token has been accepted, so now the connection gets
	// its symmetric keys (X25519 + HKDF); see package secure.
	serverPub, send, recv, err := secure.Accept(req.ClientPub)
	if err != nil {
		return failFatal(pb.ErrBadMessage, "invalid client_pub")
	}
	// LOGIN_RES is the last plaintext packet: the writer switches to
	// encryption right after it. It has to be queued BEFORE the Connect frame,
	// otherwise the game server's WELCOME_RES could overtake it and go out
	// unencrypted.
	c.enqueueMsg(outMsg{
		id:      pb.MsgLoginRes,
		payload: pb.MustMarshal(&pb.LoginRes{ServerPub: serverPub}),
		enable:  send,
	})
	if !s.backend.send(link.Frame{Kind: link.KindConnect, Session: c.id, Payload: []byte(playerID)}) {
		return failFatal(pb.ErrServerUnavailable, "game server unavailable")
	}
	c.loggedIn, c.playerID = true, playerID
	c.recv = recv // from here on the client's packets must be encrypted
	s.log.Debug("client logged in", "player", playerID, "session", c.id)
	return nil // the game server answers with WelcomeRes
}

func (s *Server) handleHeartbeat(c *client, req *pb.HeartbeatReq) error {
	c.sendMsg(pb.MsgHeartbeatRes, &pb.HeartbeatRes{
		ClientTimeMs: req.ClientTimeMs,
		ServerTimeMs: time.Now().UnixMilli(),
	})
	return nil
}

// forward is the fallback: game IDs go to the game server untouched, anything
// else is not a message a client may send.
func (s *Server) forward(c *client, m router.Msg) error {
	if !pb.IsGameMsg(m.ID) {
		return router.ErrUnknownMessage
	}
	if !s.backend.send(link.Frame{Kind: link.KindData, Session: c.id, MsgID: m.ID, Payload: m.Payload}) {
		return failFatal(pb.ErrServerUnavailable, "game server unavailable")
	}
	return nil
}

// Listen binds the public listener.
func (s *Server) Listen() error {
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return err
	}
	s.ln = ln
	return nil
}

func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// BackendUp reports whether the link to the game server is established.
func (s *Server) BackendUp() bool { return s.backend.up() }

// Serve accepts clients until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	go s.backend.run(ctx)

	go func() {
		<-ctx.Done()
		s.ln.Close()
	}()

	s.log.Info("gateway listening", "addr", s.ln.Addr().String(), "backend", s.cfg.BackendAddr)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				s.closeAllClients()
				s.wg.Wait() // every connection is bounded by closeGrace
				return nil
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			s.log.Warn("accept failed", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		s.accept(conn)
	}
}

func (s *Server) accept(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}
	switch {
	case !s.backend.up():
		s.reject(conn, pb.ErrServerUnavailable, "game server unavailable")
		return
	case s.clientCount() >= s.cfg.MaxClients:
		s.reject(conn, pb.ErrServerFull, "server full")
		return
	}

	c := newClient(s, conn, s.nextID.Add(1))
	s.register(c)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.log.Debug("client connected", "session", c.id, "remote", conn.RemoteAddr().String())
		c.run()
		s.log.Debug("client disconnected", "player", c.playerID, "session", c.id)
	}()
}

// reject tells a connection why it is not accepted, best effort, and closes it.
func (s *Server) reject(conn net.Conn, code pb.ErrorCode, msg string) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer conn.Close()
		_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
		_ = packet.Write(conn, pb.MsgErrorRes, pb.MustMarshal(&pb.ErrorRes{Code: code, Message: msg}))
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		// Give the client a moment to read before the socket goes away.
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.Copy(io.Discard, conn)
	}()
}

// dispatch routes a frame from the game server to the right client. It runs
// on the backend link's reader goroutine.
func (s *Server) dispatch(f link.Frame) {
	c := s.lookup(f.Session)
	if c == nil {
		return
	}
	switch f.Kind {
	case link.KindData:
		c.enqueue(f.MsgID, f.Payload)
	case link.KindDisconnect:
		c.closeWith(nil)
	}
}

func (s *Server) register(c *client) {
	s.mu.Lock()
	s.clients[c.id] = c
	s.mu.Unlock()
}

func (s *Server) unregister(c *client) {
	s.mu.Lock()
	delete(s.clients, c.id)
	s.mu.Unlock()
}

func (s *Server) lookup(id uint64) *client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clients[id]
}

func (s *Server) clientCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// closeAllClients is used when the game server link drops or the gateway
// shuts down: sessions on the game server are gone, so clients must
// reconnect and log in again.
func (s *Server) closeAllClients() {
	s.mu.Lock()
	all := make([]*client, 0, len(s.clients))
	for _, c := range s.clients {
		all = append(all, c)
	}
	s.mu.Unlock()
	for _, c := range all {
		c.closeWith(&pb.ErrorRes{Code: pb.ErrServerUnavailable, Message: "game server unavailable"})
	}
}
