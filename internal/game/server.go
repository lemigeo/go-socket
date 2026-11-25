// Package game is the game server: a lobby, rooms and the TCP listener the
// gateways connect to.
package game

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
)

// Config configures the game server. Zero values select defaults.
type Config struct {
	ListenAddr     string // internal address gateways connect to
	TickRate       int    // room simulation ticks per second
	MaxRoomPlayers int    // upper bound for a room's capacity
	MaxRooms       int
	LinkQueue      int // outgoing frames buffered per gateway link
	Logger         *slog.Logger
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
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// Server accepts gateway links and feeds their traffic to the lobby.
type Server struct {
	cfg   Config
	log   *slog.Logger
	lobby *Lobby
	ln    net.Listener

	mu    sync.Mutex
	links map[*link.Link]struct{}
}

func NewServer(cfg Config) *Server {
	cfg.setDefaults()
	return &Server{
		cfg:   cfg,
		log:   cfg.Logger,
		lobby: newLobby(cfg),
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

// Serve runs the lobby and accepts links until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	lobbyDone := make(chan struct{})
	go func() {
		defer close(lobbyDone)
		s.lobby.Run(ctx)
	}()
	go func() {
		<-ctx.Done()
		s.ln.Close()
		s.closeLinks()
	}()

	s.log.Info("game server listening", "addr", s.ln.Addr().String(), "tick_rate", s.cfg.TickRate)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				<-lobbyDone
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
		case link.KindConnect:
			s.lobby.post(event{kind: evConnect, link: lk, session: f.Session, payload: f.Payload})
		case link.KindDisconnect:
			s.lobby.post(event{kind: evDisconnect, link: lk, session: f.Session})
		case link.KindData:
			s.lobby.post(event{kind: evData, link: lk, session: f.Session, msgID: f.MsgID, payload: f.Payload})
		}
	})

	s.mu.Lock()
	delete(s.links, lk)
	s.mu.Unlock()
	s.lobby.post(event{kind: evLinkClosed, link: lk})
	s.log.Info("gateway disconnected", "remote", lk.RemoteAddr().String(), "err", err)
}

func (s *Server) closeLinks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for lk := range s.links {
		lk.Close()
	}
}
