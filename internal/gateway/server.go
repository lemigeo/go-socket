// Package gateway terminates client TCP connections, authenticates them and
// relays messages to the lobby server and to the game servers, each over a
// single framed TCP link.
//
// Clients speak length-prefixed protobuf packets (see package packet). The
// gateway dispatches them by message ID: IDs below 1000 (login, heartbeat)
// are handled here, everything else is forwarded without being decoded.
// After login a client waits in the lobby server: lobby messages (1000-1099)
// go there. When the lobby has started a game for the client's room it tells
// the client to move; the client then sends ENTER_GAME_REQ, and the gateway
// finds the game server in Redis (the player's location there was set by the
// lobby), attaches the session to it and from then on sends the room messages
// (1100-1999) there. The game server decides whether the player may enter. A
// client that leaves, or is turned away, is back in the lobby.
// A successful login also performs the key exchange: from the packet after
// LOGIN_RES on, everything between client and gateway is encrypted (package
// secure); the links to the backends stay plaintext.
package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/packet"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/router"
	"github.com/lemigeo/go-socket/internal/secure"
	"github.com/lemigeo/go-socket/internal/wsconn"
)

// Config configures the gateway. Zero values select defaults, except Auth and
// LobbyAddr which are required.
type Config struct {
	ListenAddr string // public address for clients
	// WSAddr, when set, also accepts browsers: a WebSocket listener whose
	// connections carry the same packets as TCP (see package wsconn). The
	// handshake is at path /ws. Empty: TCP only.
	WSAddr string
	// WSOrigins lists the Origin values browsers may connect from ("*" allows
	// any). Empty: only pages served from the gateway's own host.
	WSOrigins []string
	// WSCertFile and WSKeyFile make the WebSocket listener speak TLS (wss).
	// Leave them empty behind a load balancer that terminates TLS.
	WSCertFile, WSKeyFile string
	LobbyAddr             string // lobby server address
	// Auth verifies LoginReq.token. Not needed when IAM is set.
	Auth Authenticator
	// IAM, when set, replaces Auth: players log in with their IAM access
	// token, and entering a game is charged to their plan. See type IAM.
	IAM *IAM
	// Registry is where the gateway finds the game server of a player (and
	// that server's address). Defaults to a private in-memory registry, in
	// which no game server is ever found.
	Registry registry.Registry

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
	if c.Registry == nil {
		c.Registry = registry.NewMemory()
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// Server is the gateway.
type Server struct {
	cfg  Config
	log  *slog.Logger
	ln   net.Listener
	wsln net.Listener

	// stopMu guards stopping. Connections also arrive on the WebSocket
	// listener's goroutines, so accept must not add to wg once Serve waits.
	stopMu   sync.Mutex
	stopping bool
	lobby    *backend
	routes   *router.Router[*client]
	ctx      context.Context // set by Serve; the game links stop with it

	nextID atomic.Uint64

	gmu   sync.Mutex
	games map[string]*gameLink // by game server name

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
		games:   make(map[string]*gameLink),
		routes:  router.New[*client](),
	}
	// Without the lobby no session can exist, so its loss ends every
	// connection. Without a game server only the clients attached to it are lost.
	s.lobby = &backend{
		name:    "lobby",
		addr:    cfg.LobbyAddr,
		queue:   cfg.LinkQueue,
		log:     cfg.Logger,
		onFrame: s.dispatchLobby,
		onDown:  s.closeAllClients,
	}
	// Message ID -> handler. Before login only LoginReq gets through.
	s.routes.Use(requireLogin)
	s.routes.Handle(pb.MsgLoginReq, router.Typed(s.handleLogin))
	s.routes.Handle(pb.MsgHeartbeatReq, router.Typed(s.handleHeartbeat))
	s.routes.Handle(pb.MsgTokenUpdateReq, router.Typed(s.handleTokenUpdate))
	s.routes.Handle(pb.MsgUserInfoReq, router.NoPayload(s.handleUserInfo))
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
	var playerID string
	if s.cfg.IAM != nil {
		var err error
		if playerID, err = s.iamLogin(c, req); err != nil {
			return err
		}
	} else {
		var err error
		if playerID, err = s.cfg.Auth.Authenticate(req.Token); err != nil {
			return failFatal(pb.ErrUnauthorized, "authentication failed")
		}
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
	if !s.lobby.send(link.Frame{Kind: link.KindConnect, Session: c.id, Payload: []byte(playerID)}) {
		return failFatal(pb.ErrServerUnavailable, "lobby server unavailable")
	}
	c.loggedIn, c.playerID = true, playerID
	c.recv = recv // from here on the client's packets must be encrypted
	s.log.Debug("client logged in", "player", playerID, "session", c.id)
	return nil // the lobby server answers with WelcomeRes
}

func (s *Server) handleHeartbeat(c *client, req *pb.HeartbeatReq) error {
	c.sendMsg(pb.MsgHeartbeatRes, &pb.HeartbeatRes{
		ClientTimeMs: req.ClientTimeMs,
		ServerTimeMs: time.Now().UnixMilli(),
	})
	return nil
}

// forward is the fallback: lobby IDs go to the lobby server, room IDs to the
// game server the client is attached to, all untouched. ENTER_GAME_REQ is
// handled here. Anything else is not a message a client may send.
func (s *Server) forward(c *client, m router.Msg) error {
	if !pb.IsGameMsg(m.ID) {
		return router.ErrUnknownMessage
	}
	game := c.gameBackend()
	switch {
	case m.ID == pb.MsgEnterGameReq:
		return s.enterGame(c)
	case m.ID == pb.MsgLeaveRoomReq && game != nil:
		return s.leaveRoom(c)
	case pb.IsRoomMsg(m.ID) && game != nil:
		if !game.send(link.Frame{Kind: link.KindData, Session: c.id, MsgID: m.ID, Payload: m.Payload}) {
			return failFatal(pb.ErrServerUnavailable, "game server unavailable")
		}
		return nil
	}
	switch m.ID {
	case pb.MsgCreateRoomReq, pb.MsgJoinRoomReq, pb.MsgStartGameReq:
		// Everything that leads into a game asks IAM first (see requireQuota).
		if err := s.requireQuota(c); err != nil {
			return err
		}
	}
	// Lobby messages, and room messages from a client that is not in a game
	// (the lobby answers those with NOT_IN_ROOM).
	if !s.lobby.send(link.Frame{Kind: link.KindData, Session: c.id, MsgID: m.ID, Payload: m.Payload}) {
		return failFatal(pb.ErrServerUnavailable, "lobby server unavailable")
	}
	return nil
}

// leaveRoom takes the client out of the game: the game server drops the
// player and the lobby books the seat back and confirms with LEFT_RES. Both
// frames are queued here, in order, so a request that follows is handled by
// the lobby after the seat is released.
func (s *Server) leaveRoom(c *client) error {
	game := c.detach()
	if game == nil {
		return nil
	}
	c.takeUsage() // the player chose to go: what they used stays charged
	game.send(link.Frame{Kind: link.KindLeave, Session: c.id})
	if !s.lobby.send(link.Frame{Kind: link.KindLeave, Session: c.id}) {
		return failFatal(pb.ErrServerUnavailable, "lobby server unavailable")
	}
	return nil
}

// enterGame answers ENTER_GAME_REQ. The player's place in Redis says which
// game server to go to; it was set when the lobby started the game. Whether
// the player may actually enter is the game server's call.
func (s *Server) enterGame(c *client) error {
	if c.gameBackend() != nil {
		return fail(pb.ErrAlreadyInRoom, "already in the game")
	}
	ctx, cancel := context.WithTimeout(s.ctx, lookupTimeout)
	defer cancel()
	loc, ok, err := s.cfg.Registry.GetUserLocation(ctx, c.playerID)
	switch {
	case err != nil:
		s.log.Warn("cannot look up the player's game", "player", c.playerID, "err", err)
		return fail(pb.ErrServerUnavailable, "cannot look up the game")
	case !ok || loc.Type != registry.TypeGame || loc.Server == "":
		return fail(pb.ErrNotAttendee, "there is no game to enter")
	}
	b := s.gameBackend(ctx, loc.Server)
	if b == nil {
		// The place in Redis points at a game server that is gone.
		_ = s.cfg.Registry.ReturnToLobby(ctx, c.playerID)
		return fail(pb.ErrServerUnavailable, "game server unavailable")
	}
	// Entering the game server is what uses the service, so the plan's quota
	// is charged here (not at login), unless this is the room the player was
	// charged for already: a player who lost the connection and comes back to
	// the same room pays nothing again. When IAM says the plan does not allow
	// it, the player goes back to the lobby; a token that expired or an IAM
	// that cannot be reached leaves the player waiting to ask again.
	var usage int64
	if loc.Room == "" || loc.Paid != loc.Room {
		var err error
		if usage, err = s.charge(c); err != nil {
			s.refuseEntry(c, err)
			return err
		}
	}
	if !c.attach(b) {
		s.refund(c, usage, "enter_failed")
		return nil // the connection ended meanwhile
	}
	// Kept until the game server lets the player go: if it turns them away or
	// ends the game before it began, the charge is given back (dispatchGame).
	c.setUsage(usage)
	// Recorded before the game server can answer: a turn-away resets the
	// player's place in Redis, which must not be undone by this write.
	if usage != 0 && loc.Room != "" {
		if err := s.cfg.Registry.SetUserPaid(ctx, c.playerID, loc.Room); err != nil {
			s.log.Warn("cannot record the charge", "player", c.playerID, "room", loc.Room, "err", err)
		}
	}
	en := link.Enter{PlayerID: c.playerID}
	if !b.send(link.Frame{Kind: link.KindEnter, Session: c.id, Payload: en.Marshal()}) {
		c.detachFrom(b)
		c.takeUsage()
		_ = s.cfg.Registry.ReturnToLobby(ctx, c.playerID)
		s.refund(c, usage, "enter_failed")
		return fail(pb.ErrServerUnavailable, "game server unavailable")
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

// ListenWS binds the WebSocket listener when Config.WSAddr is set.
func (s *Server) ListenWS() error {
	if s.cfg.WSAddr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", s.cfg.WSAddr)
	if err != nil {
		return err
	}
	s.wsln = ln
	return nil
}

// WSAddr returns the address of the WebSocket listener, or nil.
func (s *Server) WSAddr() net.Addr {
	if s.wsln == nil {
		return nil
	}
	return s.wsln.Addr()
}

// serveWS runs the WebSocket listener until ctx is cancelled.
func (s *Server) serveWS(ctx context.Context) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsconn.Upgrade(w, r, s.cfg.WSOrigins)
		if err != nil {
			s.log.Debug("websocket upgrade refused", "remote", r.RemoteAddr, "err", err)
			return
		}
		s.accept(conn)
	})
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)}
	go func() {
		<-ctx.Done()
		hs.Close() // hijacked connections are not tracked; closeAllClients ends them
	}()
	s.log.Info("gateway websocket listening", "addr", s.wsln.Addr().String(), "tls", s.cfg.WSCertFile != "")
	var err error
	if s.cfg.WSCertFile != "" {
		err = hs.ServeTLS(s.wsln, s.cfg.WSCertFile, s.cfg.WSKeyFile)
	} else {
		err = hs.Serve(s.wsln)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) && ctx.Err() == nil {
		s.log.Error("websocket listener stopped", "err", err)
	}
}

// BackendUp reports whether the link to the lobby server is established.
func (s *Server) BackendUp() bool { return s.lobby.up() }

// GameUp reports whether the link to the named game server is established.
func (s *Server) GameUp(name string) bool {
	s.gmu.Lock()
	g := s.games[name]
	s.gmu.Unlock()
	return g != nil && g.b.up()
}

// Serve accepts clients until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	s.ctx = ctx
	go s.lobby.run(ctx)
	if s.wsln != nil {
		go s.serveWS(ctx)
	}

	go func() {
		<-ctx.Done()
		s.ln.Close()
	}()

	s.log.Info("gateway listening", "addr", s.ln.Addr().String(), "lobby", s.cfg.LobbyAddr)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				s.stopMu.Lock()
				s.stopping = true
				s.stopMu.Unlock()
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
	s.stopMu.Lock()
	if s.stopping {
		s.stopMu.Unlock()
		conn.Close()
		return
	}
	// wg.Add happens under stopMu, before Serve can start waiting.
	s.wg.Add(1)
	s.stopMu.Unlock()
	switch {
	case !s.lobby.up():
		s.reject(conn, pb.ErrServerUnavailable, "lobby server unavailable")
		return
	case s.clientCount() >= s.cfg.MaxClients:
		s.reject(conn, pb.ErrServerFull, "server full")
		return
	}

	c := newClient(s, conn, s.nextID.Add(1))
	s.register(c)
	go func() {
		defer s.wg.Done()
		s.log.Debug("client connected", "session", c.id, "remote", conn.RemoteAddr().String())
		c.run()
		s.log.Debug("client disconnected", "player", c.playerID, "session", c.id)
	}()
}

// reject tells a connection why it is not accepted, best effort, and closes it.
// The caller has done wg.Add(1) for it.
func (s *Server) reject(conn net.Conn, code pb.ErrorCode, msg string) {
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

// dispatchLobby routes a frame from the lobby server to the right client. It
// runs on the lobby link's reader goroutine.
func (s *Server) dispatchLobby(f link.Frame) {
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

// dispatchGame returns the handler for the frames of game server b. It runs on
// that link's reader goroutine. Frames for a client that is not attached to b
// are dropped, so a stale game link cannot talk to a client.
func (s *Server) dispatchGame(b *backend) func(link.Frame) {
	return func(f link.Frame) {
		c := s.lookup(f.Session)
		if c == nil || c.gameBackend() != b {
			return
		}
		switch f.Kind {
		case link.KindData:
			c.enqueue(f.MsgID, f.Payload)
		case link.KindLeave:
			// The game server turned the player away or ended the game: back
			// to the lobby. When the player got nothing for it, the charge is
			// given back; the call to IAM must not hold up this link, which
			// every player of the game server shares.
			c.detachFrom(b)
			if usage := c.takeUsage(); usage != 0 && s.cfg.IAM != nil && len(f.Payload) > 0 && f.Payload[0] == link.LeaveUnserved {
				go s.refund(c, usage, "game_not_served")
			}
		case link.KindDisconnect:
			c.closeWith(nil)
		}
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

// closeAllClients is used when the lobby server link drops or the gateway
// shuts down: sessions on the lobby server are gone, so clients must
// reconnect and log in again.
func (s *Server) closeAllClients() {
	s.closeClients(func(*client) bool { return true }, "lobby server unavailable")
}

// closeGameClients is used when the link to game server b drops: the clients
// attached to it lose their game and must log in again; the others are not
// affected.
func (s *Server) closeGameClients(b *backend) {
	s.closeClients(func(c *client) bool { return c.gameBackend() == b }, "game server unavailable")
}

func (s *Server) closeClients(match func(*client) bool, reason string) {
	s.mu.Lock()
	all := make([]*client, 0, len(s.clients))
	for _, c := range s.clients {
		all = append(all, c)
	}
	s.mu.Unlock()
	for _, c := range all {
		if match(c) {
			c.closeWith(&pb.ErrorRes{Code: pb.ErrServerUnavailable, Message: reason})
		}
	}
}
