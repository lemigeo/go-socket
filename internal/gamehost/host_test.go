package gamehost

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
)

// The host runs the room logic of the game it was given: it registers the
// game's name, refuses rooms for another game, and calls the logic for joins,
// leaves, messages and ticks.

func TestGameNameIsRegistered(t *testing.T) {
	h := startGame(t, nil)
	info, ok := h.reg.Server(registry.TypeGame, "g1")
	if !ok || info.Game != "fake" {
		t.Fatalf("registered: %+v", info)
	}
}

func TestRoomForAnotherGameIsRefused(t *testing.T) {
	h := startGame(t, nil)
	lobby := h.dial()
	req := link.CreateRoom{RoomID: "r1", RoomName: "x", MaxPlayers: 2, Attendees: []string{"a"}}

	req.Game = "other"
	if st := lobby.create(req); st != link.CreateWrongGame {
		t.Fatalf("status %d for another game", st)
	}
	req.Game = "fake"
	if h.rooms() != 0 {
		t.Fatalf("%d rooms after a refused request", h.rooms())
	}
	if st := lobby.create(req); st != link.CreateOK {
		t.Fatalf("status %d for the host's game", st)
	}
}

func TestHostCallsTheGamesRoomLogic(t *testing.T) {
	g := newFakeGame("fake")
	h := startGame(t, func(c *Config) { c.Game = g })
	lobby, gw := h.dial(), h.dial()
	if st := lobby.create(link.CreateRoom{RoomID: "r1", RoomName: "arena", MaxPlayers: 4, Attendees: []string{"alice"}}); st != link.CreateOK {
		t.Fatalf("create: %d", st)
	}

	// Enter: the game sees the join, and its additions are in the reply.
	gw.enter(1, "alice")
	var enter *link.Frame
	for _, f := range gw.frames(300 * time.Millisecond) {
		if f.Kind == link.KindData && f.MsgID == pb.MsgEnterGameRes {
			f := f
			enter = &f
		}
	}
	if enter == nil {
		t.Fatal("no enter-complete packet")
	}
	var res pb.JoinedRes
	if err := pb.Unmarshal(enter.Payload, &res); err != nil {
		t.Fatal(err)
	}
	if res.You != "alice" || res.Room == nil || res.Room.Id != "r1" || res.Room.Players != 1 || len(res.Players) != 1 || res.Players[0].Id != "from-the-game" {
		t.Fatalf("enter reply: %+v", &res)
	}

	// Messages of the room range reach the game, any game's part of it.
	for _, id := range []uint16{pb.MsgMoveReq, 1500} {
		gw.send(link.Frame{Kind: link.KindData, Session: 1, MsgID: id})
	}
	if fs := gw.frames(300 * time.Millisecond); !hasMsg(fs, 1, pb.MsgChatNoti) {
		t.Fatalf("the game's broadcast did not arrive: %+v", fs)
	}
	// An error the game made is shown to the client; an ID outside the room
	// range never reaches the game.
	gw.send(link.Frame{Kind: link.KindData, Session: 1, MsgID: 1199})
	gw.send(link.Frame{Kind: link.KindData, Session: 1, MsgID: 2000})
	if fs := gw.frames(300 * time.Millisecond); !hasMsg(fs, 1, pb.MsgErrorRes) {
		t.Fatalf("no error for the refused message: %+v", fs)
	}
	_, _, msgs, ticks := g.snapshot()
	if len(msgs) != 3 || msgs[0] != pb.MsgMoveReq || msgs[1] != 1500 || msgs[2] != 1199 {
		t.Fatalf("the game saw %v", msgs)
	}
	if ticks == 0 {
		t.Fatal("the game was never ticked")
	}

	// Leaving: the game is told, and the room closes.
	gw.send(link.Frame{Kind: link.KindLeave, Session: 1})
	h.waitFor("the room to close", func() bool { return h.rooms() == 0 })
	joined, left, _, _ := g.snapshot()
	if len(joined) != 1 || joined[0] != "alice" || len(left) != 1 || left[0] != "alice" {
		t.Fatalf("joined %v left %v", joined, left)
	}
}

// Two games on two servers: each asks its own game's room logic.
func TestEachServerRunsItsOwnGame(t *testing.T) {
	a, b := newFakeGame("a"), newFakeGame("b")
	ha := startGame(t, func(c *Config) { c.Game = a })
	hb := startGame(t, func(c *Config) { c.Game = b })
	for h, g := range map[*harness]string{ha: "a", hb: "b"} {
		lobby, gw := h.dial(), h.dial()
		req := link.CreateRoom{RoomID: "r", Game: g, MaxPlayers: 2, Attendees: []string{"p"}}
		if st := lobby.create(req); st != link.CreateOK {
			t.Fatalf("%s: %d", g, st)
		}
		gw.enter(1, "p")
		gw.frames(200 * time.Millisecond)
	}
	if j, _, _, _ := a.snapshot(); len(j) != 1 {
		t.Fatalf("game a saw %v", j)
	}
	if j, _, _, _ := b.snapshot(); len(j) != 1 {
		t.Fatalf("game b saw %v", j)
	}
}

// RoomEnv.Eject sends one player to the lobby; the rest stay.
func TestGameCanEjectAPlayer(t *testing.T) {
	g := newFakeGame("fake")
	h := startGame(t, func(c *Config) { c.Game = g })
	lobby, gw := h.dial(), h.dial()
	for _, p := range []string{"a", "b"} {
		_ = h.reg.SetUserLocation(context.Background(), p, registry.TypeLobby, "lobby-1")
		_ = h.reg.SetUserLocation(context.Background(), p, registry.TypeGame, "g1")
	}
	lobby.create(link.CreateRoom{RoomID: "r1", Owner: "a", MaxPlayers: 4, Attendees: []string{"a", "b"}})
	gw.enter(1, "a")
	gw.enter(2, "b")
	gw.frames(200 * time.Millisecond)

	gw.send(link.Frame{Kind: link.KindData, Session: 2, MsgID: 1198})
	fs := gw.frames(300 * time.Millisecond)
	if !hasMsg(fs, 2, pb.MsgMoveToLobbyNoti) || !hasKind(fs, 2, link.KindLeave) {
		t.Fatalf("the ejected player was not sent to the lobby: %+v", fs)
	}
	if hasMsg(fs, 1, pb.MsgMoveToLobbyNoti) {
		t.Fatal("the other player was sent away too")
	}
	h.waitFor("b to be in the lobby in Redis", func() bool { l, _ := h.reg.User("b"); return l.Type == registry.TypeLobby })
	// The lobby server of the player is told to forget the room.
	h.waitFor("the lobby to be told", func() bool {
		n, ok, _ := h.reg.PopNotice(context.Background(), "lobby-1")
		if ok && (n.Kind != registry.NoticeClosed || n.Player != "b" || n.RoomID != "r1") {
			t.Fatalf("notice: %+v", n)
		}
		return ok
	})
	if _, left, _, _ := g.snapshot(); len(left) != 1 || left[0] != "b" {
		t.Fatalf("the game saw leaves %v", left)
	}
	if h.rooms() != 1 {
		t.Fatal("the room should stay for the player that is left")
	}
}

// RoomEnv.End empties the room, returns the unused reservations and closes it;
// OnRoomClose and the game's Close hear about it once.
func TestGameCanEndTheRoom(t *testing.T) {
	g := &capGame{fakeGame: newFakeGame("fake"), closed: make(chan struct{})}
	var mu sync.Mutex
	var closedRooms []string
	h := startGame(t, func(c *Config) {
		c.Game = g
		c.OnRoomClose = func(id string) { mu.Lock(); closedRooms = append(closedRooms, id); mu.Unlock() }
	})
	lobby, gw := h.dial(), h.dial()
	lobby.create(link.CreateRoom{RoomID: "r1", Owner: "a", MaxPlayers: 2, Attendees: []string{"a", "late"}})
	gw.enter(1, "a")
	gw.frames(200 * time.Millisecond)

	gw.send(link.Frame{Kind: link.KindData, Session: 1, MsgID: 1197})
	fs := gw.frames(300 * time.Millisecond)
	if !hasMsg(fs, 1, pb.MsgMoveToLobbyNoti) {
		t.Fatalf("the player was not sent to the lobby: %+v", fs)
	}
	h.waitFor("the room to close", func() bool { return h.rooms() == 0 })
	select {
	case <-g.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the game's Close was not called")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(closedRooms) != 1 || closedRooms[0] != "r1" {
		t.Fatalf("OnRoomClose: %v", closedRooms)
	}
	// The attendee that never came is not kept waiting for a room that is gone.
	gw.enter(2, "late")
	if fs := gw.frames(300 * time.Millisecond); !hasMsg(fs, 2, pb.MsgMoveToLobbyNoti) {
		t.Fatalf("a late attendee entered a closed room: %+v", fs)
	}
}

// A game with a limit (Capped) is never asked for a bigger room, and the
// creator is known to the room; Post gets back to the room's goroutine.
func TestCappedGameOwnerAndPost(t *testing.T) {
	g := &capGame{fakeGame: newFakeGame("fake"), closed: make(chan struct{})}
	h := startGame(t, func(c *Config) { c.Game = g })
	lobby, gw := h.dial(), h.dial()
	if st := lobby.create(link.CreateRoom{RoomID: "big", Owner: "a", MaxPlayers: 8, Attendees: []string{"a", "b", "c"}}); st != link.CreateBad {
		t.Fatalf("3 attendees for a game limited to 2: status %d", st)
	}
	if st := lobby.create(link.CreateRoom{RoomID: "ok", Owner: "stranger", MaxPlayers: 8, Attendees: []string{"a", "b"}}); st != link.CreateOK {
		t.Fatalf("status %d", st)
	}
	gw.enter(1, "a")
	gw.frames(200 * time.Millisecond)
	gw.send(link.Frame{Kind: link.KindData, Session: 1, MsgID: 1196})
	var got pb.ChatNoti
	for _, f := range gw.frames(300 * time.Millisecond) {
		if f.Kind == link.KindData && f.MsgID == pb.MsgChatNoti {
			if err := pb.Unmarshal(f.Payload, &got); err != nil {
				t.Fatal(err)
			}
		}
	}
	// An owner that is not an attendee is not an owner at all.
	if got.From != "post" || got.Text != "" {
		t.Fatalf("Post notice: %+v", &got)
	}
}
