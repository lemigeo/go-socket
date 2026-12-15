// Package gamehost is what every game server has in common: the TCP listener
// the gateways and the lobby servers connect to, the rooms (one goroutine
// each), and the registration in Redis. A lobby server asks for a room and
// names the players that may enter it (KindCreateRoom); the gateway later asks
// to seat a player (KindEnter), which succeeds only for the players on that
// list.
//
// What happens inside a room is up to the Game the server is given (see
// Game and RoomLogic); the games live in their own packages under games/.
package gamehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/registry"
)

// Config configures the game server. Zero values select defaults.
type Config struct {
	// Game is the game this server runs. Required.
	Game Game

	ListenAddr     string // internal address gateways connect to
	TickRate       int    // room simulation ticks per second
	MaxRoomPlayers int    // upper bound for a room's capacity
	MaxRooms       int
	LinkQueue      int // outgoing frames buffered per gateway link
	// ReserveTTL is how long an attendee may take to enter the room that was
	// created for them before the reservation ends.
	ReserveTTL time.Duration

	// OnRoomClose is called with the room's ID whenever a room is dropped: it
	// ended, it emptied out or nobody came. It runs on the hub's goroutine, so
	// it must not block (queue the database work).
	OnRoomClose func(roomID string)

	// Name identifies this game server in Redis. Defaults to the host name;
	// give every instance its own.
	Name string
	// AdvertiseIP is the address registered in Redis for gateways to use.
	// Defaults to the listen address's host, or this machine's first
	// non-loopback IPv4 address when that is a wildcard.
	AdvertiseIP string
	// Registry receives this server's registration and where its players are.
	// Defaults to a private in-memory registry, which nobody else can read.
	Registry registry.Registry

	Logger *slog.Logger
}

func (c *Config) setDefaults() {
	if c.ListenAddr == "" {
		c.ListenAddr = ":9000"
	}
	if c.TickRate <= 0 {
		c.TickRate = 20
	}
	if c.MaxRoomPlayers <= 0 {
		c.MaxRoomPlayers = 8
	}
	if c.MaxRooms <= 0 {
		c.MaxRooms = 1000
	}
	if c.LinkQueue <= 0 {
		c.LinkQueue = 4096
	}
	if c.ReserveTTL <= 0 {
		c.ReserveTTL = 30 * time.Second
	}
	if c.Registry == nil {
		c.Registry = registry.NewMemory()
	}
	if c.Name == "" {
		c.Name, _ = os.Hostname()
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// Server accepts gateway links and feeds their traffic to the hub.
type Server struct {
	cfg Config
	log *slog.Logger
	hub *Hub
	loc *registry.Async
	ln  net.Listener

	mu    sync.Mutex
	links map[*link.Link]struct{}
}

func NewServer(cfg Config) *Server {
	if cfg.Game == nil {
		panic("gamehost: Config.Game is required")
	}
	cfg.setDefaults()
	loc := registry.NewAsync(cfg.Registry, hubInbox, cfg.Logger)
	return &Server{
		cfg:   cfg,
		log:   cfg.Logger,
		hub:   newHub(cfg, loc),
		loc:   loc,
		links: make(map[*link.Link]struct{}),
	}
}

// Listen binds the listener. It is separate from Serve so callers can read
// Addr (useful with port 0) before serving.
func (s *Server) Listen() error {
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return err
	}
	s.ln = ln
	return nil
}

func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// Serve registers this server in Redis, then runs the hub and accepts links
// until ctx is cancelled. It fails, without serving, if the registration fails.
func (s *Server) Serve(ctx context.Context) error {
	if err := s.register(ctx); err != nil {
		s.ln.Close()
		return err
	}
	defer s.deregister()

	locCtx, stopLoc := context.WithCancel(context.Background())
	locDone := make(chan struct{})
	go func() { defer close(locDone); s.loc.Run(locCtx) }()

	hubDone := make(chan struct{})
	go func() {
		defer close(hubDone)
		s.hub.Run(ctx)
		stopLoc() // the hub has queued its last location writes
	}()
	go func() {
		<-ctx.Done()
		s.ln.Close()
		s.closeLinks()
	}()

	s.log.Info("game server listening", "addr", s.ln.Addr().String(), "name", s.cfg.Name, "tick_rate", s.cfg.TickRate)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				<-hubDone
				<-locDone
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			s.log.Warn("accept failed", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go s.serveLink(conn)
	}
}

func (s *Server) serveLink(conn net.Conn) {
	lk := link.New(conn, s.cfg.LinkQueue)
	s.mu.Lock()
	s.links[lk] = struct{}{}
	s.mu.Unlock()
	s.log.Info("gateway connected", "remote", lk.RemoteAddr().String())

	err := lk.Run(func(f link.Frame) {
		switch f.Kind {
		case link.KindCreateRoom:
			s.hub.post(event{kind: evCreate, link: lk, session: f.Session, payload: f.Payload})
		case link.KindEnter:
			s.hub.post(event{kind: evEnter, link: lk, session: f.Session, payload: f.Payload})
		case link.KindLeave:
			s.hub.post(event{kind: evLeave, link: lk, session: f.Session})
		case link.KindDisconnect:
			s.hub.post(event{kind: evDisconnect, link: lk, session: f.Session})
		case link.KindData:
			s.hub.post(event{kind: evData, link: lk, session: f.Session, msgID: f.MsgID, payload: f.Payload})
		}
	})

	s.mu.Lock()
	delete(s.links, lk)
	s.mu.Unlock()
	s.hub.post(event{kind: evLinkClosed, link: lk})
	s.log.Info("gateway disconnected", "remote", lk.RemoteAddr().String(), "err", err)
}

func (s *Server) closeLinks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for lk := range s.links {
		lk.Close()
	}
}

// register announces this server (name, IP, port, room capacity) in Redis.
func (s *Server) register(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	port := 0
	if ta, ok := s.ln.Addr().(*net.TCPAddr); ok {
		port = ta.Port
	}
	info := registry.ServerInfo{
		Type: registry.TypeGame, Name: s.cfg.Name, Game: s.cfg.Game.Name(), IP: s.advertiseIP(), Port: port, MaxRooms: s.cfg.MaxRooms,
	}
	if err := s.cfg.Registry.RegisterServer(ctx, info); err != nil {
		return fmt.Errorf("game: cannot register %q in the registry: %w", s.cfg.Name, err)
	}
	s.log.Info("registered game server", "name", info.Name, "game", info.Game, "ip", info.IP, "port", info.Port, "max_rooms", info.MaxRooms)
	return nil
}

func (s *Server) deregister() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.cfg.Registry.DeregisterServer(ctx, registry.TypeGame, s.cfg.Name); err != nil {
		s.log.Warn("cannot deregister game server", "name", s.cfg.Name, "err", err)
	}
}

// advertiseIP picks the address gateways should use to reach this server.
func (s *Server) advertiseIP() string {
	if s.cfg.AdvertiseIP != "" {
		return s.cfg.AdvertiseIP
	}
	if ta, ok := s.ln.Addr().(*net.TCPAddr); ok && ta.IP != nil && !ta.IP.IsUnspecified() {
		return ta.IP.String()
	}
	return firstLocalIPv4()
}

// firstLocalIPv4 returns this machine's first non-loopback IPv4 address, or
// 127.0.0.1 when there is none.
func firstLocalIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "127.0.0.1"
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() {
			if ip4 := ipn.IP.To4(); ip4 != nil {
				return ip4.String()
			}
		}
	}
	return "127.0.0.1"
}
