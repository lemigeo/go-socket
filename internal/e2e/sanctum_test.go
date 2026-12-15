package e2e

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/games/sanctum"
	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/store"
)

// A whole sanctum game through the gateway, the lobby server and the game
// server: the creator starts the game in the lobby, the players move to the
// game server, play it, are told the result and are put back in the lobby,
// where the room row is closed.
func TestSanctumGameFromLobbyToLobby(t *testing.T) {
	mem := sanctum.NewMemory()
	for player, health := range map[string]int{"1001": 100, "2002": 20} {
		if _, err := mem.LoadOrCreateCharacter(context.Background(), player, sanctum.Character{Nickname: "n" + player, Health: health, Luck: 0}); err != nil {
			t.Fatal(err)
		}
	}
	var st atomic.Pointer[stack]
	s := startStackWith(t, gateway.Config{}, func(c *gamehost.Config) {
		c.Game = sanctum.New(sanctum.Config{Store: mem, WaitTime: 10 * time.Second, PlaceTime: 5 * time.Second, TurnTime: 5 * time.Second, GameTime: time.Minute, Reward: 100, Seed: 5})
		c.OnRoomClose = func(roomID string) {
			if s := st.Load(); s != nil {
				n, _ := strconv.ParseUint(roomID, 10, 64)
				_ = s.rooms.Finish(context.Background(), n)
			}
		}
	})
	st.Store(s)

	alice, bob := s.connect(t, "1001"), s.connect(t, "2002")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	row := rowID(t, id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)
	alice.enterGame()
	bob.enterGame()

	// The creator starts the game on the game server and the characters choose their cells.
	alice.send(pb.MsgSanctumStartReq, nil)
	m := recv[pb.SanctumMapNoti](alice, pb.MsgSanctumMapNoti)
	bob.expect(pb.MsgSanctumMapNoti)
	if m.Size != 5 || m.MapId == 0 {
		t.Fatalf("map: %+v", m)
	}
	mountain := map[[2]int32]bool{}
	for _, c := range m.Mountains {
		mountain[[2]int32{c.X, c.Y}] = true
	}
	var a, b *pb.Cell
	for y := int32(0); y < m.Size && b == nil; y++ {
		for x := int32(0); x+1 < m.Size && b == nil; x++ {
			if !mountain[[2]int32{x, y}] && !mountain[[2]int32{x + 1, y}] {
				a, b = &pb.Cell{X: x, Y: y}, &pb.Cell{X: x + 1, Y: y}
			}
		}
	}
	alice.send(pb.MsgSanctumPlaceReq, a)
	alice.expect(pb.MsgSanctumPlacedRes)
	bob.send(pb.MsgSanctumPlaceReq, b)
	bob.expect(pb.MsgSanctumPlacedRes)
	turn := recv[pb.SanctumTurnNoti](alice, pb.MsgSanctumTurnNoti)
	if turn.PlayerId != "1001" {
		t.Fatalf("turn: %+v", turn)
	}

	// A smite on bob's cell ends it: he has 20 health.
	alice.send(pb.MsgSanctumActReq, &pb.SanctumActReq{Move: a, Skill: pb.SanctumSkill_SANCTUM_SMITE, Target: b})
	end := recv[pb.SanctumEndNoti](bob, pb.MsgSanctumEndNoti)
	if end.Reason != pb.SanctumEndReason_SANCTUM_END_LAST_STANDING || len(end.Results) != 2 {
		t.Fatalf("end: %+v", end)
	}
	alice.expect(pb.MsgSanctumEndNoti)
	alice.expect(pb.MsgMoveToLobbyNoti)
	bob.expect(pb.MsgMoveToLobbyNoti)
	// The lobby forgets the finished room, so the players are free at once.
	alice.expect(pb.MsgRoomClosedNoti)
	bob.expect(pb.MsgRoomClosedNoti)

	// Everybody is back in the lobby, the room is closed everywhere, and the
	// winner is paid.
	for _, p := range []string{"1001", "2002"} {
		waitFor(t, p+" to be back in the lobby", func() bool { return s.locationIs(p, "lobby", "lobby-1") })
	}
	waitFor(t, "the game server to drop the room", func() bool { return s.gameRooms("game-1") == 0 })
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Status == store.StatusInactive && r.Participants == 0 })
	waitFor(t, "the game to be stored", func() bool { return len(mem.Games()) == 1 })
	if c, _ := mem.Character("1001"); c.Money != 100 {
		t.Fatalf("alice's money: %d", c.Money)
	}
	if c, _ := mem.Character("2002"); c.Money != 0 {
		t.Fatalf("bob's money: %d", c.Money)
	}

	// The lobby serves them again: a new room can be made and joined.
	id2 := alice.createRoom("again")
	bob.joinRoom(id2)
}
