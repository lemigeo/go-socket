package e2e

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

// These tests cover the game start: the creator starts it, the lobby picks a
// game server, the players are moved and the game server lets in only the
// players it was told about. Each test checks what a client sees and what is
// left in the database and in Redis (the in-memory stand-ins).

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// locationIs reports whether the user's place in Redis is (typ, server).
func (s *stack) locationIs(user, typ, server string) bool {
	l, ok := s.reg.User(user)
	return ok && l.Type == typ && l.Server == server
}

func (s *stack) gameRooms(name string) int {
	i, _ := s.reg.Server(registry.TypeGame, name)
	return i.Rooms
}

func rowID(t *testing.T, id string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		t.Fatalf("room ID %q is not numeric", id)
	}
	return n
}

func TestStartGameFlow(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice := s.connect(t, "1001")
	bob := s.connect(t, "bob")
	watcher := s.connect(t, "watcher")

	id := alice.createRoom("arena")
	bob.joinRoom(id)
	row := rowID(t, id)
	if got := s.reg.Members(id); len(got) != 2 || got[0] != "1001" || got[1] != "bob" {
		t.Fatalf("members in Redis = %v", got)
	}

	alice.send(pb.MsgStartGameReq, nil)
	for _, c := range []*testClient{alice, bob} {
		if m := recv[pb.RoomInfo](c, pb.MsgMoveToRoomNoti); m.Id != id || m.Name != "arena" || m.Players != 2 {
			t.Fatalf("move notice: %+v", m)
		}
	}
	// By the time the clients are told, both are marked as being on the game server.
	for _, p := range []string{"1001", "bob"} {
		if !s.locationIs(p, "game", "game-1") {
			l, _ := s.reg.User(p)
			t.Fatalf("%s is at %+v after the move notice", p, l)
		}
	}
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool {
		return r.Status == store.StatusPlaying && r.Participants == 2
	})
	waitForRooms(t, watcher, 0) // a started game is not listed

	alice.enterGame()
	bob.enterGame()
	waitFor(t, "the game server to publish its room count", func() bool { return s.gameRooms("game-1") == 1 })

	// Everybody leaves: the room is gone from the game server and the database.
	alice.send(pb.MsgLeaveRoomReq, nil)
	alice.expect(pb.MsgLeftRes)
	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	waitFor(t, "the room to close", func() bool { return s.gameRooms("game-1") == 0 })
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Status == store.StatusInactive && r.Participants == 0 })
	if got := s.reg.Members(id); len(got) != 0 {
		t.Fatalf("members left in Redis: %v", got)
	}
	for _, p := range []string{"1001", "bob"} {
		waitFor(t, p+" to be back in the lobby", func() bool { return s.locationIs(p, "lobby", "lobby-1") })
	}
}

// Every check that can refuse a start happens before anything changes.
func TestStartGameIsChecked(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice := s.connect(t, "alice")
	bob := s.connect(t, "bob")
	eve := s.connect(t, "eve")

	eve.send(pb.MsgStartGameReq, nil)
	if res := eve.expectError(pb.ErrNotInRoom); res.RequestId != uint32(pb.MsgStartGameReq) {
		t.Fatalf("request_id = %d", res.RequestId)
	}

	id := alice.createRoom("arena")
	bob.joinRoom(id)
	row := rowID(t, id)

	// Only the creator starts the game, and a refusal leaves the room as it was.
	bob.send(pb.MsgStartGameReq, nil)
	bob.expectError(pb.ErrNotRoomOwner)
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Status == store.StatusActive && r.Participants == 2 })
	if !s.locationIs("bob", "lobby", "lobby-1") {
		t.Fatal("a refused start moved bob")
	}
	bob.expectNone(pb.MsgMoveToRoomNoti, 100*time.Millisecond)

	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)

	// Starting again changes nothing and is told so.
	alice.send(pb.MsgStartGameReq, nil)
	alice.expectError(pb.ErrGameStarted)
	bob.send(pb.MsgStartGameReq, nil)
	bob.expectError(pb.ErrNotRoomOwner)
	alice.expectNone(pb.MsgMoveToRoomNoti, 100*time.Millisecond)

	// Nobody can join a game that has started.
	eve.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: id})
	eve.expectError(pb.ErrGameStarted)
}

// Without a game server the start fails, the room is open again, and the same
// room starts as soon as a game server is there.
func TestStartWithoutGameServer(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice := s.connect(t, "alice")
	watcher := s.connect(t, "watcher")
	s.stopGame()
	waitFor(t, "game-1 to deregister", func() bool {
		_, ok := s.reg.Server(registry.TypeGame, "game-1")
		return !ok
	})

	id := alice.createRoom("arena")
	row := rowID(t, id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expectError(pb.ErrNoGameServer)
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Status == store.StatusActive })
	waitForRooms(t, watcher, 1)
	if !s.locationIs("alice", "lobby", "lobby-1") {
		t.Fatal("a failed start moved alice")
	}

	s.addGameServer("game-2", nil)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	alice.enterGame()
	if !s.locationIs("alice", "game", "game-2") {
		t.Fatal("alice is not on game-2")
	}
}

// The game server with the fewest rooms gets the game, and a server that
// turns the request down (its count in Redis was out of date) is skipped.
func TestLeastBusyGameServerIsChosen(t *testing.T) {
	s := startStackWith(t, gateway.Config{}, func(c *gamehost.Config) { c.MaxRooms = 1 })
	s.addGameServer("game-2", nil)
	ctx := context.Background()
	alice, bob, carol := s.connect(t, "alice"), s.connect(t, "bob"), s.connect(t, "carol")

	// game-2 looks busier, so the first game goes to game-1.
	_ = s.reg.SetServerRooms(ctx, registry.TypeGame, "game-2", 5)
	playGame(alice)
	if !s.locationIs("alice", "game", "game-1") {
		l, _ := s.reg.User("alice")
		t.Fatalf("first game: alice at %+v, want game-1", l)
	}
	waitFor(t, "game-1 to publish 1 room", func() bool { return s.gameRooms("game-1") == 1 })

	// game-1 is full (MaxRooms 1) but a stale count says it is idle: it says
	// no, and the game goes to game-2.
	_ = s.reg.SetServerRooms(ctx, registry.TypeGame, "game-1", 0)
	playGame(bob)
	if !s.locationIs("bob", "game", "game-2") {
		l, _ := s.reg.User("bob")
		t.Fatalf("second game: bob at %+v, want game-2", l)
	}
	waitFor(t, "game-2 to publish 1 room", func() bool { return s.gameRooms("game-2") == 1 })

	// A count that says full takes a server out of the running altogether.
	_ = s.reg.SetServerRooms(ctx, registry.TypeGame, "game-1", 1)
	_ = s.reg.SetServerRooms(ctx, registry.TypeGame, "game-2", 1000) // its MaxRooms
	carolRoom := carol.createRoom("c")
	carol.send(pb.MsgStartGameReq, nil)
	carol.expectError(pb.ErrNoGameServer)
	waitFor(t, "carol's room to open again", func() bool {
		r := s.rooms.Snapshot()[rowID(t, carolRoom)]
		return r.Status == store.StatusActive
	})
}

// Only the attendees get in. A player the game server does not know is sent
// back to the lobby without touching the game that is running.
func TestNonAttendeeIsTurnedAway(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice, bob, eve := s.connect(t, "alice"), s.connect(t, "bob"), s.connect(t, "eve")
	playGame(alice, bob)

	// The gateway finds no game for eve: Redis says she is in the lobby.
	eve.send(pb.MsgEnterGameReq, nil)
	if res := eve.expectError(pb.ErrNotAttendee); res.RequestId != uint32(pb.MsgEnterGameReq) {
		t.Fatalf("request_id = %d", res.RequestId)
	}

	// Redis wrongly says eve is on game-1 (stale or tampered): the game server decides.
	if err := s.reg.SetUserLocation(context.Background(), "eve", registry.TypeGame, "game-1"); err != nil {
		t.Fatal(err)
	}
	eve.send(pb.MsgEnterGameReq, nil)
	eve.expect(pb.MsgMoveToLobbyNoti)
	waitFor(t, "eve to be put back in the lobby", func() bool { return s.locationIs("eve", "lobby", "lobby-1") })

	// She is still connected, still in the lobby, and not routed to the game.
	eve.send(pb.MsgMoveReq, &pb.MoveReq{Dx: 1})
	eve.expectError(pb.ErrNotInRoom)
	eve.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: 1})
	eve.expect(pb.MsgHeartbeatRes)

	// The players inside never noticed.
	alice.send(pb.MsgChatReq, &pb.ChatReq{Text: "still here"})
	for _, c := range []*testClient{alice, bob} {
		if m := recv[pb.ChatNoti](c, pb.MsgChatNoti); m.From != "alice" {
			t.Fatalf("chat: %+v", m)
		}
	}
	if !s.locationIs("alice", "game", "game-1") || !s.locationIs("bob", "game", "game-1") {
		t.Fatal("the players in the game were moved")
	}
}

// Entering twice does not change anything.
func TestEnteringTwiceIsRefused(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice := s.connect(t, "alice")
	playGame(alice)
	alice.send(pb.MsgEnterGameReq, nil)
	alice.expectError(pb.ErrAlreadyInRoom)
	alice.send(pb.MsgChatReq, &pb.ChatReq{Text: "hi"})
	alice.expect(pb.MsgChatNoti)
	if !s.locationIs("alice", "game", "game-1") {
		t.Fatal("alice left the game")
	}
}

// A reservation that is not used in time ends: the attendee that never came
// is back in the lobby in Redis, a room nobody entered is closed, and a late
// entry is refused.
func TestUnusedReservationExpires(t *testing.T) {
	s := startStackWith(t, gateway.Config{}, func(c *gamehost.Config) { c.ReserveTTL = 300 * time.Millisecond })
	alice, bob := s.connect(t, "alice"), s.connect(t, "bob")
	carol, dave := s.connect(t, "carol"), s.connect(t, "dave")

	// alice enters, bob does not.
	id := alice.createRoom("one")
	bob.joinRoom(id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)
	alice.enterGame()
	waitFor(t, "bob's reservation to end", func() bool { return s.locationIs("bob", "lobby", "lobby-1") })
	bob.send(pb.MsgEnterGameReq, nil)
	bob.expectError(pb.ErrNotAttendee)
	if !s.locationIs("alice", "game", "game-1") || s.gameRooms("game-1") != 1 {
		t.Fatal("alice's game was disturbed by the expiry")
	}

	// Nobody enters the second room.
	id2 := carol.createRoom("two")
	dave.joinRoom(id2)
	carol.send(pb.MsgStartGameReq, nil)
	carol.expect(pb.MsgMoveToRoomNoti)
	dave.expect(pb.MsgMoveToRoomNoti)
	waitFor(t, "the unused room to close", func() bool { return s.gameRooms("game-1") == 1 })
	for _, p := range []string{"carol", "dave"} {
		waitFor(t, p+" to be back in the lobby", func() bool { return s.locationIs(p, "lobby", "lobby-1") })
	}
	dave.send(pb.MsgEnterGameReq, nil)
	dave.expectError(pb.ErrNotAttendee)
}

// A player who left the waiting room before the start is not an attendee.
func TestPlayerWhoLeftBeforeTheStartIsNotMoved(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice, bob, carol := s.connect(t, "alice"), s.connect(t, "bob"), s.connect(t, "carol")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	carol.joinRoom(id)

	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	carol.expect(pb.MsgMoveToRoomNoti)
	bob.expectNone(pb.MsgMoveToRoomNoti, 150*time.Millisecond)
	if !s.locationIs("bob", "lobby", "lobby-1") {
		t.Fatal("bob was moved although he left")
	}
	bob.send(pb.MsgEnterGameReq, nil)
	bob.expectError(pb.ErrNotAttendee)
	alice.enterGame()
	if res := carol.enterGame(); len(res.Players) != 2 {
		t.Fatalf("carol sees %d players", len(res.Players))
	}
}

// Once the game has started a leave packet is ignored, also before the
// player has entered the game server.
func TestLeavingAfterTheMoveNoticeIsIgnored(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice, bob := s.connect(t, "alice"), s.connect(t, "bob")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	row := rowID(t, id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)

	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expectNone(pb.MsgLeftRes, 200*time.Millisecond)
	alice.send(pb.MsgLeaveRoomReq, nil) // the creator too: nobody is thrown out
	alice.expectNone(pb.MsgLeftRes, 200*time.Millisecond)
	bob.expectNone(pb.MsgRoomClosedNoti, 100*time.Millisecond)
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Participants == 2 && r.Status == store.StatusPlaying })
	if !s.locationIs("bob", "game", "game-1") {
		t.Fatal("bob must still be on the game server")
	}
	alice.enterGame()
	if res := bob.enterGame(); len(res.Players) != 2 {
		t.Fatalf("bob sees %d players", len(res.Players))
	}
}

// The creator and a member can be on different lobby servers: the move notice
// reaches the member through the inbox of the member's lobby server.
func TestMoveNoticeReachesAnotherLobbyServer(t *testing.T) {
	s := startStack(t, gateway.Config{})
	gw2 := s.addLobby("lobby-2")
	alice := s.connect(t, "alice")
	bob := dialAddr(t, gw2)
	bob.login("bob")

	id := alice.createRoom("arena")
	bob.joinRoom(id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	if m := recv[pb.RoomInfo](bob, pb.MsgMoveToRoomNoti); m.Id != id || m.Players != 2 {
		t.Fatalf("bob's move notice: %+v", m)
	}
	if l, _ := s.reg.User("bob"); l.Type != "game" || l.Server != "game-1" || l.Lobby != "lobby-2" {
		t.Fatalf("bob at %+v", l)
	}

	alice.enterGame()
	if res := bob.enterGame(); len(res.Players) != 2 {
		t.Fatalf("bob sees %d players", len(res.Players))
	}
	if ev := recv[pb.PlayerEvent](alice, pb.MsgPlayerJoinedNoti); ev.PlayerId != "bob" {
		t.Fatalf("alice was told %q joined", ev.PlayerId)
	}

	// Leaving sends bob back to his own lobby server.
	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	waitFor(t, "bob back on lobby-2", func() bool { return s.locationIs("bob", "lobby", "lobby-2") })
}

// Redis can name a game server that is gone (it crashed and left its
// entries). Entering then fails cleanly and the player is put back in the lobby.
func TestEnterFailsWhenTheGameServerIsGone(t *testing.T) {
	s := startStack(t, gateway.Config{})
	eve := s.connect(t, "eve")
	ctx := context.Background()
	_ = s.reg.RegisterServer(ctx, registry.ServerInfo{Type: registry.TypeGame, Name: "ghost", IP: "127.0.0.1", Port: 1, MaxRooms: 10})
	_ = s.reg.SetUserLocation(ctx, "eve", registry.TypeGame, "ghost")

	eve.send(pb.MsgEnterGameReq, nil)
	eve.expectError(pb.ErrServerUnavailable)
	waitFor(t, "eve to be put back in the lobby", func() bool { return s.locationIs("eve", "lobby", "lobby-1") })

	// And one that is not registered at all.
	_ = s.reg.SetUserLocation(ctx, "eve", registry.TypeGame, "never-existed")
	eve.send(pb.MsgEnterGameReq, nil)
	eve.expectError(pb.ErrServerUnavailable)
	waitFor(t, "eve to be put back in the lobby again", func() bool { return s.locationIs("eve", "lobby", "lobby-1") })
	eve.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: 1})
	eve.expect(pb.MsgHeartbeatRes)
}
