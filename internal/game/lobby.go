package game

import (
	"context"
	"log/slog"
	"sort"
	"strconv"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/router"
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
	evLinkClosed
)

// event is everything the link readers tell the lobby about.
type event struct {
	kind    eventKind
	link    *link.Link
	session uint64
	msgID   uint16
	payload []byte
}

type roomHandle struct {
	id      string
	seq     uint64
	name    string
	max     int
	players int // maintained by the lobby; it is the source of truth for capacity
	room    *Room
}

// Lobby owns every session and the room directory. All of its state is
// touched by one goroutine (Run); link readers feed it through a channel.
//
// Incoming client messages are dispatched by message ID through a router:
// lobby IDs are handled here, room IDs are forwarded to the player's room.
type Lobby struct {
	cfg     Config
	log     *slog.Logger
	events  chan event
	stopped chan struct{}
	ctx     context.Context
	routes  *router.Router[*Session]

	// Owned by Run().
	sessions map[sessionKey]*Session
	byPlayer map[string]*Session
	rooms    map[string]*roomHandle
	nextRoom uint64
}

func newLobby(cfg Config) *Lobby {
	l := &Lobby{
		cfg:      cfg,
		log:      cfg.Logger,
		events:   make(chan event, lobbyInbox),
		stopped:  make(chan struct{}),
		sessions: make(map[sessionKey]*Session),
		byPlayer: make(map[string]*Session),
		rooms:    make(map[string]*roomHandle),
		routes:   router.New[*Session](),
	}
	l.routes.Handle(pb.MsgListRoomsReq, router.NoPayload(l.handleListRooms))
	l.routes.Handle(pb.MsgCreateRoomReq, router.Typed(l.handleCreateRoom))
	l.routes.Handle(pb.MsgJoinRoomReq, router.Typed(l.handleJoinRoom))
	l.routes.Handle(pb.MsgLeaveRoomReq, router.NoPayload(l.handleLeaveRoom))
	l.routes.Fallback(l.forwardToRoom)
	return l
}

// post queues an event for the lobby; it is dropped once the lobby has stopped.
func (l *Lobby) post(ev event) {
	select {
	case l.events <- ev:
	case <-l.stopped:
	}
}

// Run processes events until ctx is cancelled.
func (l *Lobby) Run(ctx context.Context) {
	defer close(l.stopped)
	l.ctx = ctx
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-l.events:
			switch ev.kind {
			case evConnect:
				l.onConnect(ev)
			case evDisconnect:
				l.onDisconnect(ev)
			case evData:
				l.onData(ev)
			case evLinkClosed:
				l.onLinkClosed(ev.link)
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
	// One live session per player: a new login replaces the old connection.
	if old := l.byPlayer[playerID]; old != nil {
		old.sendError(pb.MsgLoginReq, pb.ErrDuplicateLogin, "logged in from another connection")
		old.Kick()
		l.removeSession(old)
	}
	s := &Session{key: key, PlayerID: playerID}
	l.sessions[key] = s
	l.byPlayer[playerID] = s
	l.log.Debug("player connected", "player", playerID, "session", ev.session)
	s.Send(pb.MsgWelcomeRes, &pb.WelcomeRes{PlayerId: playerID})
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
	if s.room != nil {
		l.leaveRoom(s)
	}
	delete(l.sessions, s.key)
	if l.byPlayer[s.PlayerID] == s {
		delete(l.byPlayer, s.PlayerID)
	}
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

// forwardToRoom is the lobby router's fallback. Room-range IDs go to the
// player's room, which has its own router; anything else is unknown.
func (l *Lobby) forwardToRoom(s *Session, m router.Msg) error {
	if !pb.IsRoomMsg(m.ID) {
		return router.ErrUnknownMessage
	}
	if s.room == nil {
		return fail(pb.ErrNotInRoom, "join a room first")
	}
	s.room.room.post(roomEvent{kind: roomMsg, sess: s, msgID: m.ID, payload: m.Payload})
	return nil
}

func (l *Lobby) handleListRooms(s *Session) error {
	handles := make([]*roomHandle, 0, len(l.rooms))
	for _, rh := range l.rooms {
		handles = append(handles, rh)
	}
	sort.Slice(handles, func(i, j int) bool { return handles[i].seq < handles[j].seq })
	list := &pb.ListRoomsRes{Rooms: make([]*pb.RoomInfo, 0, len(handles))}
	for _, rh := range handles {
		list.Rooms = append(list.Rooms, &pb.RoomInfo{
			Id: rh.id, Name: rh.name, Players: int32(rh.players), MaxPlayers: int32(rh.max),
		})
	}
	s.Send(pb.MsgListRoomsRes, list)
	return nil
}

func (l *Lobby) handleCreateRoom(s *Session, req *pb.CreateRoomReq) error {
	if s.room != nil {
		return fail(pb.ErrAlreadyInRoom, "leave the current room first")
	}
	if len(l.rooms) >= l.cfg.MaxRooms {
		return fail(pb.ErrServerFull, "too many rooms")
	}
	l.nextRoom++
	id := "r" + strconv.FormatUint(l.nextRoom, 10)
	name := sanitize(req.Name, maxRoomName)
	if name == "" {
		name = "room " + id
	}
	max := int(req.MaxPlayers)
	if max <= 0 || max > l.cfg.MaxRoomPlayers {
		max = l.cfg.MaxRoomPlayers
	}
	rh := &roomHandle{id: id, seq: l.nextRoom, name: name, max: max}
	rh.room = newRoom(id, name, max, l.cfg.TickRate, l.log)
	l.rooms[id] = rh
	go rh.room.run(l.ctx)
	l.joinRoom(s, rh)
	return nil
}

func (l *Lobby) handleJoinRoom(s *Session, req *pb.JoinRoomReq) error {
	if s.room != nil {
		return fail(pb.ErrAlreadyInRoom, "leave the current room first")
	}
	rh := l.rooms[req.RoomId]
	if rh == nil {
		return fail(pb.ErrRoomNotFound, "no such room")
	}
	if rh.players >= rh.max {
		return fail(pb.ErrRoomFull, "room is full")
	}
	l.joinRoom(s, rh)
	return nil
}

func (l *Lobby) handleLeaveRoom(s *Session) error {
	if s.room == nil {
		return fail(pb.ErrNotInRoom, "not in a room")
	}
	l.leaveRoom(s)
	s.Send(pb.MsgLeftRes, nil)
	return nil
}

func (l *Lobby) joinRoom(s *Session, rh *roomHandle) {
	rh.players++
	s.room = rh
	rh.room.post(roomEvent{kind: roomJoin, sess: s})
}

// leaveRoom removes s from its room and shuts the room down when it empties.
// Because the lobby is the only sender, no event can reach a stopped room.
func (l *Lobby) leaveRoom(s *Session) {
	rh := s.room
	s.room = nil
	rh.players--
	rh.room.post(roomEvent{kind: roomLeave, sess: s})
	if rh.players == 0 {
		delete(l.rooms, rh.id)
		rh.room.post(roomEvent{kind: roomStop})
	}
}
