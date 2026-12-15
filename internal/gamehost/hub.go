package gamehost

import (
	"context"
	"log/slog"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
)

const (
	maxPlayerIDLen = 64
	maxRoomIDLen   = 64
	maxRoomName    = 1024
	hubInbox       = 4096
)

type eventKind uint8

const (
	evCreate eventKind = iota + 1 // a lobby server asks for a room
	evEnter
	evLeave
	evDisconnect
	evData
	evLinkClosed
	evRoomEject // a room sends one of its players to the lobby
	evRoomEnd   // a room is over
)

// event is everything the link readers tell the hub about.
type event struct {
	kind    eventKind
	link    *link.Link
	session uint64
	msgID   uint16
	payload []byte
	rh      *roomHandle // evRoomEject, evRoomEnd
	sess    *Session    // evRoomEject
	// unserved: the players sent to the lobby got nothing for entering
	// (evRoomEject, evRoomEnd); the gateway refunds them.
	unserved bool
}

type roomHandle struct {
	id        string
	name      string
	max       int
	players   int // maintained by the hub; it is the source of truth for capacity
	attendees map[string]struct{}
	pending   map[string]struct{} // attendees that have not entered yet
	deadline  time.Time           // when the pending attendees' reservation ends
	room      *Room
}

// Hub owns every session and room of the game server. All of its state is
// touched by one goroutine (Run); link readers feed it through a channel.
//
// A room exists because a lobby server asked for it (KindCreateRoom) with the
// list of players that may play in it. Each attendee holds a reservation
// until they enter or the reservation times out. A player that asks to enter
// (KindEnter, from the gateway) without a reservation is turned away and
// sent back to the lobby. The room is dropped when it is empty and nobody is
// left to enter.
type Hub struct {
	cfg     Config
	log     *slog.Logger
	loc     *registry.Async // where each user is, in Redis
	events  chan event
	stopped chan struct{}
	ctx     context.Context
	now     func() time.Time

	// Owned by Run().
	sessions map[sessionKey]*Session
	byPlayer map[string]*Session // the sessions that are seated in a room
	rooms    map[string]*roomHandle
	reserved map[string]string // player ID -> ID of the room they may enter
}

func newHub(cfg Config, loc *registry.Async) *Hub {
	return &Hub{
		cfg:      cfg,
		log:      cfg.Logger,
		loc:      loc,
		events:   make(chan event, hubInbox),
		stopped:  make(chan struct{}),
		now:      time.Now,
		sessions: make(map[sessionKey]*Session),
		byPlayer: make(map[string]*Session),
		rooms:    make(map[string]*roomHandle),
		reserved: make(map[string]string),
	}
}

// post queues an event for the hub; it is dropped once the hub has stopped.
func (h *Hub) post(ev event) {
	select {
	case h.events <- ev:
	case <-h.stopped:
	}
}

// postFromRoom queues an event sent by a room's goroutine. The hub's inbox
// may be full while the hub is itself waiting for the room's inbox, so it
// never blocks the room.
func (h *Hub) postFromRoom(ev event) {
	select {
	case h.events <- ev:
	case <-h.stopped:
	default:
		go h.post(ev)
	}
}

// Run processes events until ctx is cancelled.
func (h *Hub) Run(ctx context.Context) {
	defer close(h.stopped)
	h.ctx = ctx
	period := h.cfg.ReserveTTL / 4
	if period < 10*time.Millisecond {
		period = 10 * time.Millisecond
	}
	expiry := time.NewTicker(period)
	defer expiry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			h.expire(h.now())
		case ev := <-h.events:
			switch ev.kind {
			case evCreate:
				h.onCreate(ev)
			case evEnter:
				h.onEnter(ev)
			case evLeave, evDisconnect:
				h.onLeave(ev)
			case evData:
				h.onData(ev)
			case evLinkClosed:
				h.onLinkClosed(ev.link)
			case evRoomEject:
				h.onRoomEject(ev.rh, ev.sess, ev.unserved)
			case evRoomEnd:
				h.onRoomEnd(ev.rh, ev.unserved)
			}
		}
	}
}

// onCreate answers a lobby server's request for a room.
func (h *Hub) onCreate(ev event) {
	status := h.createRoom(ev.payload)
	ev.link.Send(link.Frame{Kind: link.KindCreateRoomRes, Session: ev.session, Payload: []byte{status}})
}

// createRoom checks the request before it changes anything.
func (h *Hub) createRoom(payload []byte) byte {
	req, err := link.ParseCreateRoom(payload)
	if err != nil || req.RoomID == "" || len(req.RoomID) > maxRoomIDLen {
		return link.CreateBad
	}
	if req.Game != h.cfg.Game.Name() {
		return link.CreateWrongGame
	}
	max := int(req.MaxPlayers)
	if max <= 0 || max > h.cfg.MaxRoomPlayers {
		max = h.cfg.MaxRoomPlayers
	}
	if c, ok := h.cfg.Game.(Capped); ok && max > c.MaxPlayers() {
		max = c.MaxPlayers()
	}
	if len(req.Attendees) == 0 || len(req.Attendees) > max {
		return link.CreateBad
	}
	attendees := make(map[string]struct{}, len(req.Attendees))
	for _, p := range req.Attendees {
		if p == "" || len(p) > maxPlayerIDLen {
			return link.CreateBad
		}
		if _, dup := attendees[p]; dup {
			return link.CreateBad
		}
		attendees[p] = struct{}{}
	}

	if old := h.rooms[req.RoomID]; old != nil {
		// A retried request is not an error as long as it asks for the same.
		if sameSet(old.attendees, attendees) {
			return link.CreateOK
		}
		return link.CreateConflict
	}
	if len(h.rooms) >= h.cfg.MaxRooms {
		return link.CreateFull
	}

	rh := &roomHandle{
		id:        req.RoomID,
		name:      Sanitize(req.RoomName, maxRoomName),
		max:       max,
		attendees: attendees,
		pending:   make(map[string]struct{}, len(attendees)),
		deadline:  h.now().Add(h.cfg.ReserveTTL),
	}
	for p := range attendees {
		rh.pending[p] = struct{}{}
		// A player waits in one room only: a newer reservation replaces an old one.
		if prev := h.rooms[h.reserved[p]]; prev != nil && prev != rh {
			delete(prev.pending, p)
			h.closeIfDone(prev)
		}
		h.reserved[p] = rh.id
	}
	owner := ""
	if _, ok := attendees[req.Owner]; ok {
		owner = req.Owner
	}
	rh.room = newRoom(h.cfg.Game, rh.id, rh.name, owner, rh.max, h.cfg.TickRate, h.log,
		func(s *Session, unserved bool) {
			h.postFromRoom(event{kind: evRoomEject, rh: rh, sess: s, unserved: unserved})
		},
		func(unserved bool) { h.postFromRoom(event{kind: evRoomEnd, rh: rh, unserved: unserved}) })
	h.rooms[rh.id] = rh
	go rh.room.run(h.ctx)
	h.publishRooms()
	h.log.Debug("room created", "room", rh.id, "attendees", len(attendees))
	return link.CreateOK
}

func sameSet(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// onEnter seats a player that holds a reservation. Everyone else is sent back
// to the lobby.
func (h *Hub) onEnter(ev event) {
	key := sessionKey{ev.link, ev.session}
	en, err := link.ParseEnter(ev.payload)
	if err != nil || en.PlayerID == "" || len(en.PlayerID) > maxPlayerIDLen {
		h.log.Warn("bad enter frame", "session", ev.session, "err", err)
		ev.link.Send(link.Frame{Kind: link.KindDisconnect, Session: ev.session})
		return
	}
	s := &Session{key: key, PlayerID: en.PlayerID}

	// Entering twice, or from a second connection, changes nothing: the
	// player is where they should be.
	if h.sessions[key] != nil || h.byPlayer[s.PlayerID] != nil {
		s.sendError(pb.MsgEnterGameReq, pb.ErrAlreadyInRoom, "already in the game")
		return
	}

	rh := h.rooms[h.reserved[s.PlayerID]]
	if rh == nil {
		h.turnAway(s)
		return
	}
	if _, ok := rh.pending[s.PlayerID]; !ok {
		h.turnAway(s)
		return
	}

	delete(rh.pending, s.PlayerID)
	delete(h.reserved, s.PlayerID)
	h.sessions[key] = s
	h.byPlayer[s.PlayerID] = s
	rh.players++
	s.room = rh
	rh.room.post(roomEvent{kind: roomJoin, sess: s})
	h.log.Debug("player entered", "player", s.PlayerID, "room", rh.id)
}

// turnAway answers a player that is not an attendee: their state in Redis goes
// back to the lobby, the client is told to go there, and the gateway stops
// routing its room messages to this server.
func (h *Hub) turnAway(s *Session) {
	h.sendToLobby(s, true)
	h.log.Info("player refused: not an attendee", "player", s.PlayerID)
}

// sendToLobby puts the player's state in Redis back to the lobby, tells the
// client to go there and makes the gateway stop routing its room messages here.
// unserved tells the gateway that the player got nothing for entering, so it
// gives back what the player was charged (link.LeaveUnserved).
func (h *Hub) sendToLobby(s *Session, unserved bool) {
	h.loc.ReturnToLobby(s.PlayerID)
	s.Send(pb.MsgMoveToLobbyNoti, nil)
	f := link.Frame{Kind: link.KindLeave, Session: s.key.id}
	if unserved {
		f.Payload = []byte{link.LeaveUnserved}
	}
	s.key.link.Send(f)
}

// onRoomEject is a room sending one of its players to the lobby.
func (h *Hub) onRoomEject(rh *roomHandle, s *Session, unserved bool) {
	if s == nil || s.room != rh {
		return // left already
	}
	h.sendToLobby(s, unserved)
	h.releaseInLobby(rh, s.PlayerID)
	h.removeSession(s)
	h.log.Debug("player sent to the lobby", "player", s.PlayerID, "room", rh.id)
}

// releaseInLobby makes the player's lobby server forget the room: the lobby
// still has the player in the room they were called to, and would refuse a new
// room or a join until then. It is the same notice the lobby sends when a
// waiting room is closed, so the client gets ROOM_CLOSED_NOTI and the room is
// gone from the member list in Redis.
func (h *Hub) releaseInLobby(rh *roomHandle, player string) {
	roomID, name := rh.id, rh.name
	h.loc.Do(func(ctx context.Context, reg registry.Registry) {
		_ = reg.RemoveRoomMember(ctx, roomID, player)
		if loc, ok, err := reg.GetUserLocation(ctx, player); err == nil && ok && loc.Lobby != "" {
			_ = reg.PushNotice(ctx, loc.Lobby, registry.Notice{Kind: registry.NoticeClosed, Player: player, RoomID: roomID, RoomName: name})
		}
	})
}

// onRoomEnd is a room declaring itself over: everybody goes back to the lobby,
// the reservations that were never used end and the room closes.
func (h *Hub) onRoomEnd(rh *roomHandle, unserved bool) {
	if h.rooms[rh.id] != rh {
		return
	}
	for _, s := range h.sessions {
		if s.room == rh {
			h.sendToLobby(s, unserved)
			h.releaseInLobby(rh, s.PlayerID)
			h.removeSession(s)
		}
	}
	for p := range rh.pending {
		if h.reserved[p] == rh.id {
			delete(h.reserved, p)
			h.loc.ReturnToLobby(p)
			h.releaseInLobby(rh, p)
		}
	}
	rh.pending = map[string]struct{}{}
	h.closeIfDone(rh)
}

// expire ends the reservations that were not used in time and drops the rooms
// nobody is in. The attendees that never came are put back in the lobby in Redis.
func (h *Hub) expire(now time.Time) {
	for _, rh := range h.rooms {
		if len(rh.pending) == 0 || now.Before(rh.deadline) {
			continue
		}
		for p := range rh.pending {
			if h.reserved[p] == rh.id {
				delete(h.reserved, p)
				h.loc.ReturnToLobby(p)
			}
		}
		rh.pending = map[string]struct{}{}
		h.closeIfDone(rh)
	}
}

// onLeave handles both an explicit leave and a disconnect: either way the
// player is no longer in a room on this server.
func (h *Hub) onLeave(ev event) {
	if s := h.sessions[sessionKey{ev.link, ev.session}]; s != nil {
		h.removeSession(s)
	}
}

func (h *Hub) onLinkClosed(lk *link.Link) {
	for key, s := range h.sessions {
		if key.link == lk {
			h.removeSession(s)
		}
	}
}

// removeSession takes s out of its room. Because the hub is the only sender,
// no event can reach a stopped room.
func (h *Hub) removeSession(s *Session) {
	delete(h.sessions, s.key)
	if h.byPlayer[s.PlayerID] == s {
		delete(h.byPlayer, s.PlayerID)
	}
	rh := s.room
	s.room = nil
	if rh == nil {
		return
	}
	rh.players--
	rh.room.post(roomEvent{kind: roomLeave, sess: s})
	h.log.Debug("player left", "player", s.PlayerID, "room", rh.id)
	h.closeIfDone(rh)
}

// closeIfDone shuts a room down once it is empty and nobody can still enter.
func (h *Hub) closeIfDone(rh *roomHandle) {
	if rh.players > 0 || len(rh.pending) > 0 || h.rooms[rh.id] != rh {
		return
	}
	delete(h.rooms, rh.id)
	if h.cfg.OnRoomClose != nil {
		h.cfg.OnRoomClose(rh.id)
	}
	rh.room.post(roomEvent{kind: roomStop})
	h.publishRooms()
	h.log.Debug("room closed", "room", rh.id)
}

// publishRooms tells Redis how many rooms this server hosts, so the lobby
// servers can pick the least busy one.
func (h *Hub) publishRooms() {
	h.loc.SetServerRooms(registry.TypeGame, h.cfg.Name, len(h.rooms))
}

// onData forwards a room message to the player's room. The gateway only sends
// room-range IDs here; anything else is answered as unknown.
func (h *Hub) onData(ev event) {
	s := h.sessions[sessionKey{ev.link, ev.session}]
	if s == nil {
		return // left already; the leave event is in flight
	}
	if !pb.IsRoomMsg(ev.msgID) {
		s.sendError(ev.msgID, pb.ErrUnknownMessage, "unknown message id "+pb.MsgName(ev.msgID))
		return
	}
	s.room.room.post(roomEvent{kind: roomMsg, sess: s, msgID: ev.msgID, payload: ev.payload})
}
