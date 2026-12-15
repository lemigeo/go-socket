package gamehost

import (
	"sync"
	"time"

	"github.com/lemigeo/go-socket/internal/pb"
)

// fakeGame is the smallest game: it records what the host tells its rooms, and
// answers every message with a chat notification that carries the message ID.
// The host is tested with it, so the tests do not depend on a real game.
type fakeGame struct {
	name string

	mu     sync.Mutex
	joined []string
	left   []string
	msgs   []uint16
	ticks  int
}

func newFakeGame(name string) *fakeGame { return &fakeGame{name: name} }

func (g *fakeGame) Name() string                   { return g.name }
func (g *fakeGame) NewRoom(env *RoomEnv) RoomLogic { return &fakeRoom{g: g, env: env} }

func (g *fakeGame) snapshot() (joined, left []string, msgs []uint16, ticks int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.joined...), append([]string(nil), g.left...), append([]uint16(nil), g.msgs...), g.ticks
}

type fakeRoom struct {
	g   *fakeGame
	env *RoomEnv
}

func (r *fakeRoom) OnJoin(p *Session, res *pb.JoinedRes) {
	r.g.mu.Lock()
	r.g.joined = append(r.g.joined, p.PlayerID)
	r.g.mu.Unlock()
	res.Players = []*pb.PlayerState{{Id: "from-the-game"}} // a game may add to the enter reply
}

func (r *fakeRoom) OnLeave(p *Session) {
	r.g.mu.Lock()
	r.g.left = append(r.g.left, p.PlayerID)
	r.g.mu.Unlock()
}

func (r *fakeRoom) OnMessage(p *Session, id uint16, _ []byte) error {
	r.g.mu.Lock()
	r.g.msgs = append(r.g.msgs, id)
	r.g.mu.Unlock()
	switch id {
	case 1199:
		return Fail(pb.ErrBadMessage, "the fake game refuses 1199")
	case 1198: // the sender is sent to the lobby
		r.env.Eject(p)
		return nil
	case 1197: // the game is over
		r.env.End()
		return nil
	case 1196: // work that finishes on another goroutine comes back through Post
		go r.env.Post(func() { r.env.Broadcast(pb.MsgChatNoti, &pb.ChatNoti{From: "post", Text: r.env.Owner()}) })
		return nil
	}
	r.env.Broadcast(pb.MsgChatNoti, &pb.ChatNoti{From: p.PlayerID, Text: "ok"})
	return nil
}

func (r *fakeRoom) Tick(time.Time) {
	r.g.mu.Lock()
	r.g.ticks++
	r.g.mu.Unlock()
}

// capGame limits its rooms to two players and notes when its rooms are closed.
type capGame struct {
	*fakeGame
	closed chan struct{}
}

func (g *capGame) MaxPlayers() int { return 2 }
func (g *capGame) NewRoom(env *RoomEnv) RoomLogic {
	return &closingRoom{fakeRoom: fakeRoom{g: g.fakeGame, env: env}, closed: g.closed}
}

type closingRoom struct {
	fakeRoom
	closed chan struct{}
}

func (r *closingRoom) Close() { close(r.closed) }
