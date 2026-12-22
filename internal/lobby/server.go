// Package lobby is the lobby server. After login a client waits here: it can
// list, create and join rooms. The room list lives in the database (package
// store), so any number of lobby servers can run at once. The lobby does not
// run any game: when a room's creator starts the game, the lobby picks a game
// server (package game), has it create the room for the players in it and
// tells them to move there.
package lobby

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

// Config configures the lobby server. Zero values select defaults.
type Config struct {
	ListenAddr     string // internal address gateways connect to
	MaxRoomPlayers int    // capacity of a room without its own (room.max_players 0); also the upper bound for a room's own
	ListLimit      int    // most rooms returned by one room list
	LinkQueue      int    // outgoing frames buffered per gateway link
	DBQueue        int    // database jobs buffered before new requests are refused

	// RoomWait is how long a waiting room waits for players. When it is over
	// the lobby starts the game by itself with whoever is in the room (the game
	// server fills the empty seats with bots). 0: a room waits for its creator.
	RoomWait time.Duration
	// RoomRetry is how long the lobby waits before it tries again to start a
	// room whose waiting time is over, when it could not (the creator had a
	// database request running, the database failed). Default 1s.
	RoomRetry time.Duration

	// MaxStarts bounds the game starts that wait on game servers at once.
	MaxStarts int
	// GameTimeout bounds one request for a room to a game server.
	GameTimeout time.Duration
	// NoticeInterval is how often the lobby looks into its Redis inbox for
	// players that another lobby server moved.
	NoticeInterval time.Duration

	// Game is the game this lobby server's rooms are played in; only game
	// servers that run it are asked for rooms. Empty: any game server. A
	// product with several games runs a lobby (and a room table) per game.
	Game string

	// Rooms is the shared room list. Defaults to a private in-memory store,
	// which is not shared with other lobby servers and forgets everything on exit.
	Rooms store.Rooms

	// Name identifies this lobby server in Redis (the server a user is on).
	// Defaults to the host name; give every instance its own.
	Name string
	// Registry records where each user is. Defaults to a private in-memory
	// registry, which nobody else can read.
	Registry registry.Registry

	Logger *slog.Logger
}

func (c *Config) setDefaults() {
	if c.ListenAddr == "" {
		c.ListenAddr = ":9100"
	}
	if c.MaxRoomPlayers <= 0 {
		c.MaxRoomPlayers = 8
	}
	if c.ListLimit <= 0 {
		c.ListLimit = 100
	}
	if c.LinkQueue <= 0 {
		c.LinkQueue = 4096
	}
	if c.DBQueue <= 0 {
		c.DBQueue = 4096
	}
	if c.MaxStarts <= 0 {
		c.MaxStarts = 64
	}
	if c.GameTimeout <= 0 {
		c.GameTimeout = 5 * time.Second
	}
	if c.NoticeInterval <= 0 {
		c.NoticeInterval = 100 * time.Millisecond
	}
	if c.Rooms == nil {
		c.Rooms = store.NewMemory()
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

// Server accepts gateway links and feeds their traffic to the lobby.
type Server struct {
	cfg    Config
	log    *slog.Logger
	lobby  *Lobby
	worker *store.Worker
	loc    *registry.Async
	ln     net.Listener

	mu    sync.Mutex
	links map[*link.Link]struct{}
}

func NewServer(cfg Config) *Server {
	cfg.setDefaults()
	worker := store.NewWorker(cfg.DBQueue, cfg.Logger)
	loc := registry.NewAsync(cfg.Registry, cfg.DBQueue, cfg.Logger)
	return &Server{
		cfg:    cfg,
		log:    cfg.Logger,
		lobby:  newLobby(cfg, worker, loc),
		worker: worker,
		loc:    loc,
		links:  make(map[*link.Link]struct{}),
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

// Serve runs the lobby and accepts links until ctx is cancelled. The rooms in
// the database are not touched at start-up: other lobby servers may own them.
// On shutdown the lobby releases the seats of its sessions first, and the
// database worker keeps running until those releases are written.
func (s *Server) Serve(ctx context.Context) error {
	workerCtx, stopWorker := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		s.lobby.Run(ctx)
		stopWorker()
	}()
	go func() { defer wg.Done(); s.worker.Run(workerCtx) }()
	go func() { defer wg.Done(); s.loc.Run(workerCtx) }()
	go func() { defer wg.Done(); s.pollNotices(ctx) }()
	go func() {
		<-ctx.Done()
		s.ln.Close()
		s.closeLinks()
	}()

	s.log.Info("lobby server listening", "addr", s.ln.Addr().String(), "name", s.cfg.Name)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				wg.Wait() // the worker flushes its queue before returning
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
		case link.KindLeave:
			s.lobby.post(event{kind: evLeave, link: lk, session: f.Session})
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

// pollNotices moves the players that other lobby servers put in this server's
// inbox in Redis, until ctx is cancelled.
func (s *Server) pollNotices(ctx context.Context) {
	t := time.NewTicker(s.cfg.NoticeInterval)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			n, ok, err := s.cfg.Registry.PopNotice(opCtx, s.cfg.Name)
			cancel()
			if err != nil {
				if !failing {
					s.log.Warn("cannot read the notice inbox", "err", err)
				}
				failing = true
				break
			}
			failing = false
			if !ok {
				break
			}
			s.lobby.post(event{kind: evNotice, notice: n})
		}
	}
}
