package game

import (
	"context"
	"log/slog"
	"math"
	"math/rand/v2"
	"time"

	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/router"
)

const (
	worldW      = 100.0
	worldH      = 100.0
	playerSpeed = 20.0 // world units per second
	maxChatLen  = 200
	roomInbox   = 1024
)

type roomEventKind uint8

const (
	roomJoin roomEventKind = iota + 1
	roomLeave
	roomMsg // a client message in the room ID range; dispatched by the room's router
	roomStop
)

type roomEvent struct {
	kind    roomEventKind
	sess    *Session
	msgID   uint16
	payload []byte
}

type playerState struct {
	sess   *Session
	x, y   float64
	dx, dy float64 // movement intent, |(dx,dy)| <= 1
}

// Room is one game instance. A single goroutine (run) owns all of its state,
// so no locks are needed: everything else talks to it through its inbox.
//
// The lobby is the only sender and keeps join/leave counts itself, so the
// room never has to report back. Client messages are dispatched by ID
// through the room's own router.
type Room struct {
	id       string
	name     string
	max      int
	tickRate int
	log      *slog.Logger
	routes   *router.Router[*Session]

	inbox chan roomEvent
	done  chan struct{}

	// Owned by run().
	players []*playerState // join order; rooms are small, so linear scans are fine
	tick    uint64
	dirty   bool // something changed since the last state broadcast
}

func newRoom(id, name string, max, tickRate int, log *slog.Logger) *Room {
	r := &Room{
		id:       id,
		name:     name,
		max:      max,
		tickRate: tickRate,
		log:      log.With("room", id),
		routes:   router.New[*Session](),
		inbox:    make(chan roomEvent, roomInbox),
		done:     make(chan struct{}),
	}
	r.routes.Handle(pb.MsgMoveReq, router.Typed(r.onMove))
	r.routes.Handle(pb.MsgChatReq, router.Typed(r.onChat))
	return r
}

// post delivers an event to the room. It blocks only if the inbox is full
// and gives up once the room has stopped.
func (r *Room) post(ev roomEvent) {
	select {
	case r.inbox <- ev:
	case <-r.done:
	}
}

func (r *Room) run(ctx context.Context) {
	defer close(r.done)
	r.log.Debug("room started", "name", r.name)
	ticker := time.NewTicker(time.Second / time.Duration(r.tickRate))
	defer ticker.Stop()
	for {
		select {
		case ev := <-r.inbox:
			if ev.kind == roomStop {
				r.log.Debug("room stopped")
				return
			}
			r.handle(ev)
		case <-ticker.C:
			r.update()
		case <-ctx.Done():
			return
		}
	}
}

func (r *Room) handle(ev roomEvent) {
	switch ev.kind {
	case roomJoin:
		r.onJoin(ev.sess)
	case roomLeave:
		r.onLeave(ev.sess)
	case roomMsg:
		if err := r.routes.Dispatch(ev.sess, ev.msgID, ev.payload); err != nil {
			replyError(r.log, ev.sess, ev.msgID, err)
		}
	}
}

func (r *Room) find(s *Session) *playerState {
	for _, p := range r.players {
		if p.sess == s {
			return p
		}
	}
	return nil
}

func (r *Room) onJoin(s *Session) {
	if r.find(s) != nil {
		return
	}
	r.players = append(r.players, &playerState{
		sess: s,
		x:    rand.Float64() * worldW,
		y:    rand.Float64() * worldH,
	})
	r.dirty = true
	info := r.info()
	s.Send(pb.MsgJoinedRes, &pb.JoinedRes{Room: info, You: s.PlayerID, Players: r.snapshot()})
	r.broadcastExcept(s, pb.MsgPlayerJoinedNoti, &pb.PlayerEvent{PlayerId: s.PlayerID})
}

func (r *Room) onLeave(s *Session) {
	for i, p := range r.players {
		if p.sess == s {
			r.players = append(r.players[:i], r.players[i+1:]...)
			r.dirty = true
			r.broadcast(pb.MsgPlayerLeftNoti, &pb.PlayerEvent{PlayerId: s.PlayerID})
			return
		}
	}
}

func (r *Room) onMove(s *Session, req *pb.MoveReq) error {
	p := r.find(s)
	if p == nil {
		return nil // already left; the lobby's leave event is in flight
	}
	dx, dy := float64(req.Dx), float64(req.Dy)
	// Protobuf floats can carry NaN and Inf; they would poison the position.
	if math.IsNaN(dx) || math.IsInf(dx, 0) || math.IsNaN(dy) || math.IsInf(dy, 0) {
		return fail(pb.ErrBadMessage, "move must be finite")
	}
	if l := math.Hypot(dx, dy); l > 1 {
		dx, dy = dx/l, dy/l // diagonal movement must not be faster
	}
	p.dx, p.dy = dx, dy
	return nil
}

func (r *Room) onChat(s *Session, req *pb.ChatReq) error {
	if r.find(s) == nil {
		return nil
	}
	text := sanitize(req.Text, maxChatLen)
	if text == "" {
		return nil
	}
	r.broadcast(pb.MsgChatNoti, &pb.ChatNoti{From: s.PlayerID, Text: text})
	return nil
}

// update advances the simulation by one tick and broadcasts the new state if
// anything changed.
func (r *Room) update() {
	if len(r.players) == 0 {
		return
	}
	r.tick++
	dt := 1.0 / float64(r.tickRate)
	for _, p := range r.players {
		if p.dx == 0 && p.dy == 0 {
			continue
		}
		p.x = clamp(p.x+p.dx*playerSpeed*dt, 0, worldW)
		p.y = clamp(p.y+p.dy*playerSpeed*dt, 0, worldH)
		r.dirty = true
	}
	if r.dirty {
		r.broadcast(pb.MsgStateNoti, &pb.StateNoti{Tick: r.tick, Players: r.snapshot()})
		r.dirty = false
	}
}

func (r *Room) info() *pb.RoomInfo {
	return &pb.RoomInfo{Id: r.id, Name: r.name, Players: int32(len(r.players)), MaxPlayers: int32(r.max)}
}

func (r *Room) snapshot() []*pb.PlayerState {
	out := make([]*pb.PlayerState, len(r.players))
	for i, p := range r.players {
		out[i] = &pb.PlayerState{Id: p.sess.PlayerID, X: float32(round2(p.x)), Y: float32(round2(p.y))}
	}
	return out
}

// broadcast encodes once and sends the same bytes to everyone.
func (r *Room) broadcast(id uint16, m pb.Message) {
	r.broadcastExcept(nil, id, m)
}

func (r *Room) broadcastExcept(skip *Session, id uint16, m pb.Message) {
	payload, err := pb.Marshal(m)
	if err != nil {
		r.log.Error("cannot encode broadcast", "msg", pb.MsgName(id), "err", err)
		return
	}
	for _, p := range r.players {
		if p.sess != skip {
			p.sess.SendRaw(id, payload)
		}
	}
}

func clamp(v, lo, hi float64) float64 { return math.Min(math.Max(v, lo), hi) }

func round2(v float64) float64 { return math.Round(v*100) / 100 }
