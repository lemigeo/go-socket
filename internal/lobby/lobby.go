package lobby

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/router"
	"github.com/lemigeo/go-socket/internal/store"
)

const (
	maxPlayerIDLen = 64
	maxRoomName    = 32
	lobbyInbox     = 4096
)

type eventKind uint8

const (
	evConnect eventKind = iota + 1
	evDisconnect
	evData
	evLeave      // the client left its room (from the gateway)
	evLinkClosed // a gateway link died
	evResult     // a database or Redis job finished; run is its continuation
	evNotice     // another lobby server tells us to move one of our players
)

// event is everything the link readers and the database worker tell the lobby.
type event struct {
	kind    eventKind
	link    *link.Link
	session uint64
	msgID   uint16
	payload []byte
	run     func() // evResult: executed on the lobby goroutine
	notice  registry.Notice
}

// Lobby owns the sessions of one lobby server instance. All of its state is
// touched by one goroutine (Run); link readers and the database worker feed
// it through a channel, and nothing in here waits for the database.
//
// Several lobby servers can run side by side, so the lobby keeps no room list
// of its own: rooms, seats and the room list live in the database (package
// store), and every change is one atomic statement. A player waits in the
// lobby after login. Creating or joining a room books a seat in a waiting
// room; nobody plays yet. The room's creator starts the game (START_GAME_REQ),
// see startgame.go.
type Lobby struct {
	cfg     Config
	log     *slog.Logger
	rooms   store.Rooms
	worker  *store.Worker
	loc     *registry.Async // where each user is, in Redis
	events  chan event
	stopped chan struct{}
	routes  *router.Router[*Session]
	ctx     context.Context // set by Run; the game start jobs stop with it
	slots   chan struct{}   // limits the game starts that talk to game servers at once

	// Owned by Run().
	sessions map[sessionKey]*Session
	byPlayer map[string]*Session
}

func newLobby(cfg Config, worker *store.Worker, loc *registry.Async) *Lobby {
	l := &Lobby{
		cfg:      cfg,
		log:      cfg.Logger,
		rooms:    cfg.Rooms,
		worker:   worker,
		loc:      loc,
		events:   make(chan event, lobbyInbox),
		stopped:  make(chan struct{}),
		slots:    make(chan struct{}, cfg.MaxStarts),
		sessions: make(map[sessionKey]*Session),
		byPlayer: make(map[string]*Session),
		routes:   router.New[*Session](),
	}
	l.routes.Handle(pb.MsgListRoomsReq, router.NoPayload(l.handleListRooms))
	l.routes.Handle(pb.MsgCreateRoomReq, router.Typed(l.handleCreateRoom))
	l.routes.Handle(pb.MsgJoinRoomReq, router.Typed(l.handleJoinRoom))
	l.routes.Handle(pb.MsgStartGameReq, router.NoPayload(l.handleStartGame))
	// A LeaveRoomReq reaches the lobby as data while the client is still in
	// the waiting room; once it is in the game, the gateway sends KindLeave.
	l.routes.Handle(pb.MsgLeaveRoomReq, router.NoPayload(l.handleLeaveData))
	l.routes.Fallback(l.fallback)
	return l
}

// post queues an event for the lobby; it is dropped once the lobby has stopped.
func (l *Lobby) post(ev event) {
	select {
	case l.events <- ev:
	case <-l.stopped:
	}
}

// submit runs job on the database worker and then fn on the lobby goroutine
// with the job's outcome. It returns false if the worker's queue is full.
func (l *Lobby) submit(job func(ctx context.Context), fn func()) bool {
	return l.worker.Submit(func(ctx context.Context) {
		job(ctx)
		l.post(event{kind: evResult, run: fn})
	})
}

// Run processes events until ctx is cancelled. On the way out it gives every
// booked seat back, so a clean shutdown leaves no phantom participants.
func (l *Lobby) Run(ctx context.Context) {
	defer close(l.stopped)
	l.ctx = ctx
	for {
		select {
		case <-ctx.Done():
			for _, s := range l.sessions {
				s.gone = true
				l.leaveRoom(s)
				l.loc.RemoveUser(s.PlayerID)
			}
			return
		case ev := <-l.events:
			switch ev.kind {
			case evConnect:
				l.onConnect(ev)
			case evDisconnect:
				l.onDisconnect(ev)
			case evData:
				l.onData(ev)
			case evLeave:
				l.onLeave(ev)
			case evNotice:
				l.onNotice(ev.notice)
			case evLinkClosed:
				l.onLinkClosed(ev.link)
			case evResult:
				ev.run()
			}
		}
	}
}

func (l *Lobby) onConnect(ev event) {
	key := sessionKey{ev.link, ev.session}
	playerID := string(ev.payload)
	if _, exists := l.sessions[key]; exists {
		return
	}
	if playerID == "" || len(playerID) > maxPlayerIDLen {
		ev.link.Send(link.Frame{Kind: link.KindDisconnect, Session: ev.session})
		return
	}
	// One live session per player on this lobby: a new login replaces the old
	// connection. (A login that lands on another lobby instance is not seen.)
	if old := l.byPlayer[playerID]; old != nil {
		old.sendError(pb.MsgLoginReq, pb.ErrDuplicateLogin, "logged in from another connection")
		old.Kick()
		l.removeSession(old)
	}
	s := newSession(key, playerID)
	l.sessions[key] = s
	l.byPlayer[playerID] = s
	l.log.Debug("player connected", "player", playerID, "session", ev.session)
	s.Send(pb.MsgWelcomeRes, &pb.WelcomeRes{PlayerId: playerID})
	l.loc.EnterLobby(playerID, l.cfg.Name)
}

func (l *Lobby) onDisconnect(ev event) {
	if s := l.sessions[sessionKey{ev.link, ev.session}]; s != nil {
		l.removeSession(s)
	}
}

func (l *Lobby) onLinkClosed(lk *link.Link) {
	for key, s := range l.sessions {
		if key.link == lk {
			l.removeSession(s)
		}
	}
}

func (l *Lobby) removeSession(s *Session) {
	s.gone = true
	switch {
	case s.exiting:
		// the running leave finishes the job (it sees s.gone)
	case s.inRoom && !s.busy:
		l.exitRoom(s, false)
	default:
		l.leaveRoom(s)
	}
	delete(l.sessions, s.key)
	if l.byPlayer[s.PlayerID] == s {
		delete(l.byPlayer, s.PlayerID)
	}
	l.loc.RemoveUser(s.PlayerID)
	l.log.Debug("player disconnected", "player", s.PlayerID)
}

// onData routes one client message by its ID.
func (l *Lobby) onData(ev event) {
	s := l.sessions[sessionKey{ev.link, ev.session}]
	if s == nil {
		return
	}
	if err := l.routes.Dispatch(s, ev.msgID, ev.payload); err != nil {
		replyError(l.log, s, ev.msgID, err)
	}
}

// fallback answers everything the lobby has no handler for. Room messages
// only reach the lobby when the client is not in the game.
func (l *Lobby) fallback(s *Session, m router.Msg) error {
	if pb.IsRoomMsg(m.ID) {
		if s.inRoom {
			return fail(pb.ErrNotInRoom, "the game has not started for you")
		}
		return fail(pb.ErrNotInRoom, "join a room first")
	}
	return router.ErrUnknownMessage
}

// handleListRooms answers with the active rooms of the database, whichever
// lobby server created them.
func (l *Lobby) handleListRooms(s *Session) error {
	var (
		list []store.Room
		err  error
	)
	ok := l.submit(func(ctx context.Context) {
		list, err = l.rooms.ListActive(ctx, l.cfg.ListLimit)
	}, func() {
		if err != nil {
			l.log.Error("list rooms failed", "err", err)
			s.sendError(pb.MsgListRoomsReq, pb.ErrInternal, "cannot list rooms")
			return
		}
		res := &pb.ListRoomsRes{Rooms: make([]*pb.RoomInfo, 0, len(list))}
		for _, r := range list {
			res.Rooms = append(res.Rooms, &pb.RoomInfo{
				Id: strconv.FormatUint(r.ID, 10), Name: r.Name,
				Players: int32(r.Participants), MaxPlayers: int32(l.capacity(r.Max)),
			})
		}
		s.Send(pb.MsgListRoomsRes, res)
	})
	if !ok {
		return fail(pb.ErrServerFull, "server busy, try again")
	}
	return nil
}

// handleCreateRoom inserts the room. Its ID is the database's auto-increment
// ID, so the room exists once the insert has finished. The room keeps the
// capacity the creator asked for (2 up to the lobby's capacity); without one it
// takes the lobby's capacity. A room with its own capacity starts only when full.
func (l *Lobby) handleCreateRoom(s *Session, req *pb.CreateRoomReq) error {
	if s.inRoom || s.busy {
		return fail(pb.ErrAlreadyInRoom, "already in a room or waiting for one")
	}
	name := sanitize(req.Name, maxRoomName)
	if name == "" {
		name = sanitize(s.PlayerID+"'s room", maxRoomName)
	}
	var roomMax uint32
	if req.MaxPlayers > 0 {
		roomMax = uint32(req.MaxPlayers)
		if roomMax < 2 {
			roomMax = 2
		}
		if limit := uint32(l.cfg.MaxRoomPlayers); roomMax > limit {
			roomMax = limit
		}
	}
	var (
		id  uint64
		err error
	)
	ok := l.submit(func(ctx context.Context) {
		id, err = l.rooms.CreateWithMax(ctx, name, s.UID, roomMax)
	}, func() {
		s.busy = false
		switch {
		case err != nil:
			l.log.Error("create room failed", "err", err)
			if !s.gone {
				s.sendError(pb.MsgCreateRoomReq, pb.ErrInternal, "cannot create room")
			}
		case s.gone:
			l.release(id) // the creator left while the insert was running
		default:
			l.log.Debug("room created", "room", id, "requested_max", req.MaxPlayers, "max", roomMax, "lobby_capacity", l.cfg.MaxRoomPlayers)
			l.joined(s, id, name, 1, roomMax, 0, true)
			l.armRoomTimer(s, id)
		}
	})
	if !ok {
		return fail(pb.ErrServerFull, "server busy, try again")
	}
	s.busy = true
	return nil
}

// handleJoinRoom takes a seat with one atomic database update, so the
// capacity holds even when several lobby servers admit players at once.
func (l *Lobby) handleJoinRoom(s *Session, req *pb.JoinRoomReq) error {
	if s.inRoom || s.busy {
		return fail(pb.ErrAlreadyInRoom, "already in a room or waiting for one")
	}
	id, perr := strconv.ParseUint(req.RoomId, 10, 64)
	if perr != nil {
		return fail(pb.ErrRoomNotFound, "no such room")
	}
	var (
		room store.Room
		err  error
	)
	ok := l.submit(func(ctx context.Context) {
		room, err = l.rooms.Join(ctx, id, uint32(l.cfg.MaxRoomPlayers))
	}, func() {
		s.busy = false
		switch {
		case errors.Is(err, store.ErrRoomNotFound):
			if !s.gone {
				s.sendError(pb.MsgJoinRoomReq, pb.ErrRoomNotFound, "no such room")
			}
		case errors.Is(err, store.ErrRoomFull):
			if !s.gone {
				s.sendError(pb.MsgJoinRoomReq, pb.ErrRoomFull, "room is full")
			}
		case errors.Is(err, store.ErrRoomStarted):
			if !s.gone {
				s.sendError(pb.MsgJoinRoomReq, pb.ErrGameStarted, "the game has already started")
			}
		case err != nil:
			l.log.Error("join room failed", "room", id, "err", err)
			if !s.gone {
				s.sendError(pb.MsgJoinRoomReq, pb.ErrInternal, "cannot join room")
			}
		case s.gone:
			l.release(id)
		default:
			l.joined(s, room.ID, room.Name, room.Participants, room.Max, room.Age, false)
		}
	})
	if !ok {
		return fail(pb.ErrServerFull, "server busy, try again")
	}
	s.busy = true
	return nil
}

// joined records the booked seat, adds the player to the room's member list in
// Redis (the game start reads it there, whichever lobby server it runs on) and
// answers with JOINED_RES.
func (l *Lobby) joined(s *Session, roomID uint64, name string, players, roomMax uint32, age time.Duration, owner bool) {
	s.inRoom, s.roomID, s.owner = true, roomID, owner
	l.loc.AddRoomMember(strconv.FormatUint(roomID, 10), s.PlayerID)
	s.Send(pb.MsgJoinedRes, &pb.JoinedRes{
		Room: &pb.RoomInfo{
			Id: strconv.FormatUint(roomID, 10), Name: name,
			Players: int32(players), MaxPlayers: int32(l.capacity(roomMax)), RemainingMs: l.remaining(age),
		},
		You: s.PlayerID,
	})
	if !owner { // the creator is alone in a new room: nobody to tell
		l.announce(registry.NoticeUpdate, roomID, name, int(players), l.capacity(roomMax), l.remaining(age))
	}
	l.log.Debug("player in waiting room", "player", s.PlayerID, "room", roomID, "owner", owner)
}

// onLeave: the gateway reports that the client left the game it had entered.
func (l *Lobby) onLeave(ev event) {
	s := l.sessions[sessionKey{ev.link, ev.session}]
	if s == nil {
		return
	}
	if !s.inRoom {
		s.sendError(pb.MsgLeaveRoomReq, pb.ErrNotInRoom, "not in a room")
		return
	}
	l.leave(s)
}

// leave gives the seat back, confirms with LEFT_RES and puts the player back
// in the lobby in Redis.
func (l *Lobby) leave(s *Session) {
	l.leaveRoom(s)
	s.Send(pb.MsgLeftRes, nil)
	l.loc.SetUserLocation(s.PlayerID, registry.TypeLobby, l.cfg.Name)
}

// leaveRoom gives s's seat back (a no-op when it has none). The database
// worker is ordered, so a join that follows is handled after the release.
func (l *Lobby) leaveRoom(s *Session) {
	if !s.inRoom {
		return
	}
	s.inRoom, s.owner = false, false
	l.loc.RemoveRoomMember(strconv.FormatUint(s.roomID, 10), s.PlayerID)
	l.release(s.roomID)
}

// capacity is the number of seats of a room whose own capacity is roomMax
// (0: none, so the lobby's capacity).
func (l *Lobby) capacity(roomMax uint32) int {
	return int(store.Capacity(roomMax, uint32(l.cfg.MaxRoomPlayers)))
}

// remaining is the time a room of the given age has left (in ms, at least 1),
// or 0 when rooms have no waiting time.
func (l *Lobby) remaining(age time.Duration) int64 {
	if l.cfg.RoomWait <= 0 {
		return 0
	}
	left := (l.cfg.RoomWait - age).Milliseconds()
	if left < 1 {
		left = 1
	}
	return left
}

// armRoomTimer starts the waiting time of a room its creator s has just made.
// The creator's lobby server keeps the timer, so a lobby that restarts forgets
// it (the room is still there, and its creator starts it by hand).
func (l *Lobby) armRoomTimer(s *Session, roomID uint64) {
	if l.cfg.RoomWait <= 0 {
		return
	}
	time.AfterFunc(l.cfg.RoomWait, func() {
		l.post(event{kind: evResult, run: func() { l.autoStart(s, roomID) }})
	})
}

// release gives a seat in room id back to the database.
func (l *Lobby) release(id uint64) {
	ok := l.worker.Submit(func(ctx context.Context) {
		if err := l.rooms.Leave(ctx, id); err != nil {
			l.log.Error("releasing a seat failed", "room", id, "err", err)
		}
	})
	if !ok {
		l.log.Error("database queue full, seat not released", "room", id)
	}
}
