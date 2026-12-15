package gamehost

import (
	"context"
	"log/slog"
	"time"

	"github.com/lemigeo/go-socket/internal/pb"
)

const roomInbox = 1024

type roomEventKind uint8

const (
	roomJoin roomEventKind = iota + 1
	roomLeave
	roomMsg // a client message in the room ID range; handled by the game's logic
	roomStop
	roomFunc // fn runs on the room's goroutine (RoomEnv.Post)
)

type roomEvent struct {
	kind    roomEventKind
	sess    *Session
	msgID   uint16
	payload []byte
	fn      func()
}

// Room runs one game instance. A single goroutine (run) owns the room's
// state and its game logic, so no locks are needed: everything else talks to
// it through its inbox.
//
// The hub is the only sender and keeps join/leave counts itself, so the
// room never has to report back.
type Room struct {
	env   *RoomEnv
	logic RoomLogic
	log   *slog.Logger

	inbox chan roomEvent
	done  chan struct{}
}

// newRoom creates the room; owner is the lobby's creator of the game (or ""),
// eject and end are what RoomEnv.Eject and RoomEnv.End do (the hub's business).
func newRoom(g Game, id, name, owner string, max, tickRate int, log *slog.Logger, eject func(*Session, bool), end func(bool)) *Room {
	log = log.With("room", id)
	env := &RoomEnv{id: id, name: name, owner: owner, max: max, tickRate: tickRate, log: log, eject: eject, end: end}
	r := &Room{
		env:   env,
		log:   log,
		inbox: make(chan roomEvent, roomInbox),
		done:  make(chan struct{}),
	}
	env.post = func(fn func()) { r.post(roomEvent{kind: roomFunc, fn: fn}) }
	r.logic = g.NewRoom(env)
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
	r.log.Debug("room started", "name", r.env.name)
	ticker := time.NewTicker(time.Second / time.Duration(r.env.tickRate))
	defer ticker.Stop()
	for {
		select {
		case ev := <-r.inbox:
			if ev.kind == roomStop {
				if c, ok := r.logic.(Closer); ok {
					c.Close()
				}
				r.log.Debug("room stopped")
				return
			}
			r.handle(ev)
		case now := <-ticker.C:
			r.logic.Tick(now)
		case <-ctx.Done():
			return
		}
	}
}

func (r *Room) handle(ev roomEvent) {
	switch ev.kind {
	case roomFunc:
		ev.fn()
	case roomJoin:
		if r.env.Has(ev.sess) {
			return
		}
		r.env.add(ev.sess)
		res := &pb.JoinedRes{Room: r.env.Info(), You: ev.sess.PlayerID}
		r.logic.OnJoin(ev.sess, res)
		ev.sess.Send(pb.MsgEnterGameRes, res)
	case roomLeave:
		if r.env.remove(ev.sess) {
			r.logic.OnLeave(ev.sess)
		}
	case roomMsg:
		if !r.env.Has(ev.sess) {
			return // already left; the hub's leave event is in flight
		}
		if err := r.logic.OnMessage(ev.sess, ev.msgID, ev.payload); err != nil {
			replyError(r.log, ev.sess, ev.msgID, err)
		}
	}
}
