package sandbox

import (
	"math"
	"math/rand/v2"
	"time"

	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/router"
)

const (
	worldW      = 100.0
	worldH      = 100.0
	playerSpeed = 20.0 // world units per second
	maxChatLen  = 200
)

type playerState struct {
	sess   *gamehost.Session
	x, y   float64
	dx, dy float64 // movement intent, |(dx,dy)| <= 1
}

// room is one sandbox room. The host calls it from the room's goroutine only.
type room struct {
	env    *gamehost.RoomEnv
	routes *router.Router[*gamehost.Session]

	players []*playerState // join order, like env.Members()
	tick    uint64
	dirty   bool // something changed since the last state broadcast
}

func newRoom(env *gamehost.RoomEnv) *room {
	r := &room{env: env, routes: router.New[*gamehost.Session]()}
	r.routes.Handle(pb.MsgMoveReq, router.Typed(r.onMove))
	r.routes.Handle(pb.MsgChatReq, router.Typed(r.onChat))
	return r
}

func (r *room) find(s *gamehost.Session) *playerState {
	for _, p := range r.players {
		if p.sess == s {
			return p
		}
	}
	return nil
}

// OnJoin gives the player a random spot and adds the current players to the
// enter-complete packet.
func (r *room) OnJoin(s *gamehost.Session, res *pb.JoinedRes) {
	if r.find(s) != nil {
		return
	}
	r.players = append(r.players, &playerState{
		sess: s,
		x:    rand.Float64() * worldW,
		y:    rand.Float64() * worldH,
	})
	r.dirty = true
	res.Players = r.snapshot()
	r.env.BroadcastExcept(s, pb.MsgPlayerJoinedNoti, &pb.PlayerEvent{PlayerId: s.PlayerID})
}

func (r *room) OnLeave(s *gamehost.Session) {
	for i, p := range r.players {
		if p.sess == s {
			r.players = append(r.players[:i], r.players[i+1:]...)
			r.dirty = true
			r.env.Broadcast(pb.MsgPlayerLeftNoti, &pb.PlayerEvent{PlayerId: s.PlayerID})
			return
		}
	}
}

func (r *room) OnMessage(s *gamehost.Session, id uint16, payload []byte) error {
	return r.routes.Dispatch(s, id, payload)
}

func (r *room) onMove(s *gamehost.Session, req *pb.MoveReq) error {
	p := r.find(s)
	if p == nil {
		return nil // already left; the hub's leave event is in flight
	}
	dx, dy := float64(req.Dx), float64(req.Dy)
	// Protobuf floats can carry NaN and Inf; they would poison the position.
	if math.IsNaN(dx) || math.IsInf(dx, 0) || math.IsNaN(dy) || math.IsInf(dy, 0) {
		return gamehost.Fail(pb.ErrBadMessage, "move must be finite")
	}
	if l := math.Hypot(dx, dy); l > 1 {
		dx, dy = dx/l, dy/l // diagonal movement must not be faster
	}
	p.dx, p.dy = dx, dy
	return nil
}

func (r *room) onChat(s *gamehost.Session, req *pb.ChatReq) error {
	if r.find(s) == nil {
		return nil
	}
	text := gamehost.Sanitize(req.Text, maxChatLen)
	if text == "" {
		return nil
	}
	r.env.Broadcast(pb.MsgChatNoti, &pb.ChatNoti{From: s.PlayerID, Text: text})
	return nil
}

// Tick advances the simulation by one step and broadcasts the new state if
// anything changed.
func (r *room) Tick(time.Time) {
	if len(r.players) == 0 {
		return
	}
	r.tick++
	dt := 1.0 / float64(r.env.TickRate())
	for _, p := range r.players {
		if p.dx == 0 && p.dy == 0 {
			continue
		}
		p.x = clamp(p.x+p.dx*playerSpeed*dt, 0, worldW)
		p.y = clamp(p.y+p.dy*playerSpeed*dt, 0, worldH)
		r.dirty = true
	}
	if r.dirty {
		r.env.Broadcast(pb.MsgStateNoti, &pb.StateNoti{Tick: r.tick, Players: r.snapshot()})
		r.dirty = false
	}
}

func (r *room) snapshot() []*pb.PlayerState {
	out := make([]*pb.PlayerState, len(r.players))
	for i, p := range r.players {
		out[i] = &pb.PlayerState{Id: p.sess.PlayerID, X: float32(round2(p.x)), Y: float32(round2(p.y))}
	}
	return out
}

func clamp(v, lo, hi float64) float64 { return math.Min(math.Max(v, lo), hi) }

func round2(v float64) float64 { return math.Round(v*100) / 100 }
