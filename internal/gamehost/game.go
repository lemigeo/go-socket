package gamehost

import (
	"log/slog"
	"time"

	"github.com/lemigeo/go-socket/internal/pb"
)

// Game is one kind of game the host can run. The host handles everything that
// is the same for every game (links to the gateways and lobby servers, room
// requests, reservations, entering, leaving, registration in Redis); a Game
// supplies what happens inside a room. A new game is a new package under
// games/ that implements Game and RoomLogic, and an entry in games/games.go.
type Game interface {
	// Name identifies the game ("sandbox", "sanctum"). It is registered in
	// Redis with the server, and a lobby server only asks servers that run
	// its game for rooms.
	Name() string
	// NewRoom creates the logic of one room. It is called by the host with the
	// room's environment and must not block.
	NewRoom(env *RoomEnv) RoomLogic
}

// Capped is implemented by a game that has an upper limit for the players of
// a room (the sanctum board only has room for six characters). The host never
// creates a room for more attendees than that, whatever the lobby asks for.
type Capped interface {
	MaxPlayers() int
}

// RoomLogic is the game inside one room. The host calls every method from the
// room's goroutine, one at a time, so the logic owns its state without locks.
// A method must not block: a slow room only delays itself, but it also delays
// the players' messages in it.
type RoomLogic interface {
	// OnJoin is called after p has entered. The host then sends p the
	// ENTER_GAME_RES (enter complete) packet with res; the logic may fill in
	// more fields of res (for example the current players) before it returns.
	// The player is already in env.Members().
	OnJoin(p *Session, res *pb.JoinedRes)
	// OnLeave is called after p has left or disconnected. p is no longer in
	// env.Members().
	OnLeave(p *Session)
	// OnMessage handles a message of the room's ID range from a player in the
	// room. An error made with Fail is shown to the client; the router errors
	// (unknown ID, bad payload) are answered by the host; any other error is
	// logged and answered as an internal error.
	OnMessage(p *Session, msgID uint16, payload []byte) error
	// Tick is called TickRate times a second while the room exists.
	Tick(now time.Time)
}

// A game that must be told when the room is over can also implement Closer.
// Close is called once, from the room's goroutine, after the room has been
// taken off the hub and before its goroutine stops. Whoever is still in the
// room has already been sent to the lobby, so it is only for cleaning up.
type Closer interface {
	Close()
}

// RoomEnv is what a room's logic can see and use. It belongs to the room's
// goroutine; do not hand it to other goroutines.
type RoomEnv struct {
	id       string
	name     string
	max      int
	tickRate int
	log      *slog.Logger
	owner    string     // the player that started the game in the lobby; "" when unknown
	members  []*Session // join order; rooms are small, so linear scans are fine

	// Set by the hub before the room's goroutine starts.
	post  func(fn func())
	eject func(s *Session, unserved bool)
	end   func(unserved bool)
}

func (e *RoomEnv) ID() string          { return e.id }
func (e *RoomEnv) Name() string        { return e.name }
func (e *RoomEnv) MaxPlayers() int     { return e.max }
func (e *RoomEnv) TickRate() int       { return e.tickRate }
func (e *RoomEnv) Log() *slog.Logger   { return e.log }
func (e *RoomEnv) Members() []*Session { return e.members }

// Owner is the ID of the player that started the game in the lobby, or "" when
// the lobby did not say. It is always one of the room's attendees.
func (e *RoomEnv) Owner() string { return e.owner }

// Post runs fn later on the room's goroutine, in order with the room's other
// events. It is the way back into the room for work that was started on
// another goroutine (a database call, say) and it is safe to call from any
// goroutine. fn is dropped once the room has stopped.
func (e *RoomEnv) Post(fn func()) { e.post(fn) }

// Eject sends p back to the lobby: the client gets MOVE_TO_LOBBY_NOTI, its
// place in Redis is the lobby again and the gateway stops routing room
// messages to this server. OnLeave follows. Ejecting somebody who is not in
// the room does nothing.
func (e *RoomEnv) Eject(p *Session) { e.eject(p, false) }

// EjectUnserved is Eject for a player who got nothing for entering: the
// gateway gives back what the player was charged for the game. Use it when the
// game could not be played for them (they came too late, say).
func (e *RoomEnv) EjectUnserved(p *Session) { e.eject(p, true) }

// End ejects everybody that is in the room and everybody that still holds a
// reservation, and closes the room. It is how a game says it is over.
func (e *RoomEnv) End() { e.end(false) }

// EndUnserved is End for a game that was over before it was played (too few
// players, say): everybody in the room gets back what they were charged.
func (e *RoomEnv) EndUnserved() { e.end(true) }

// Info is the room as the client sees it, with the current player count.
func (e *RoomEnv) Info() *pb.RoomInfo {
	return &pb.RoomInfo{Id: e.id, Name: e.name, Players: int32(len(e.members)), MaxPlayers: int32(e.max)}
}

// Has reports whether s is in the room.
func (e *RoomEnv) Has(s *Session) bool {
	for _, m := range e.members {
		if m == s {
			return true
		}
	}
	return false
}

// Broadcast encodes m once and sends it to every member.
func (e *RoomEnv) Broadcast(id uint16, m pb.Message) { e.BroadcastExcept(nil, id, m) }

// BroadcastExcept is Broadcast without skip (which may be nil).
func (e *RoomEnv) BroadcastExcept(skip *Session, id uint16, m pb.Message) {
	var payload []byte
	if m != nil {
		var err error
		if payload, err = pb.Marshal(m); err != nil {
			e.log.Error("cannot encode broadcast", "msg", pb.MsgName(id), "err", err)
			return
		}
	}
	for _, p := range e.members {
		if p != skip {
			p.SendRaw(id, payload)
		}
	}
}

func (e *RoomEnv) add(s *Session) { e.members = append(e.members, s) }

func (e *RoomEnv) remove(s *Session) bool {
	for i, m := range e.members {
		if m == s {
			e.members = append(e.members[:i], e.members[i+1:]...)
			return true
		}
	}
	return false
}
