package e2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/store"
)

// These tests are about the waiting time of a room with its own capacity
// (lobby.Config.RoomWait): it cannot be started by hand until it is full, so
// the end of the waiting time must always lead to a start.

func (c *testClient) createRoomOf(name string, max int32) string {
	c.t.Helper()
	c.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: name, MaxPlayers: max})
	return recv[pb.JoinedRes](c, pb.MsgJoinedRes).Room.Id
}

// gatedRooms holds the creator's start request: StartExpired waits for the
// gate and then says the room is not full.
type gatedRooms struct {
	store.Rooms
	gate chan struct{}
}

func (g *gatedRooms) StartExpired(ctx context.Context, id, uid uint64, wait time.Duration) (store.Room, error) {
	select {
	case <-g.gate:
	case <-ctx.Done():
	}
	return store.Room{}, store.ErrRoomNotFull
}

// failingAutoStart makes the automatic start fail, so only the creator's own
// start can begin the game (as if the lobby that held the timer had restarted).
type failingAutoStart struct{ store.Rooms }

func (failingAutoStart) StartNow(context.Context, uint64, uint64) (store.Room, error) {
	return store.Room{}, errors.New("database down")
}

// The timer rings while the creator has a start request running: the start is
// tried again once the request is over, instead of never.
func TestAutoStartIsTriedAgainWhenTheCreatorIsBusy(t *testing.T) {
	gate := make(chan struct{})
	s := startStackFull(t, gateway.Config{}, nil, 3, 300*time.Millisecond, 30*time.Millisecond,
		func(r store.Rooms) store.Rooms { return &gatedRooms{Rooms: r, gate: gate} })
	alice := s.connect(t, "alice")
	alice.createRoomOf("arena", 3)

	time.Sleep(150 * time.Millisecond)
	alice.send(pb.MsgStartGameReq, nil) // blocked in the database until the gate opens
	time.Sleep(350 * time.Millisecond)  // the timer rang meanwhile and found alice busy
	close(gate)

	alice.expectError(pb.ErrBadMessage) // the room was not full for her own start
	alice.expect(pb.MsgMoveToRoomNoti)  // the waiting time is over: the lobby starts it
}

// The creator may start a room that is not full once its waiting time is over,
// even when nothing started it by itself.
func TestACreatorStartsAnExpiredRoomByHand(t *testing.T) {
	s := startStackFull(t, gateway.Config{}, nil, 3, 300*time.Millisecond, 30*time.Millisecond,
		func(r store.Rooms) store.Rooms { return failingAutoStart{r} })
	alice := s.connect(t, "alice")
	alice.createRoomOf("arena", 3)

	alice.send(pb.MsgStartGameReq, nil)
	alice.expectError(pb.ErrBadMessage) // not full, and not old enough

	time.Sleep(400 * time.Millisecond)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
}
