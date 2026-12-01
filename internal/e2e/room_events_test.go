package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/store"
)

// These tests cover what the lobby does while a room is still waiting: room
// updates for everybody, the creator closing the room, and the leave packet
// being ignored once the game has started.

func (c *testClient) expectUpdate(id string, players int32) {
	c.t.Helper()
	got := recv[pb.RoomInfo](c, pb.MsgRoomUpdateNoti)
	if got.Id != id || got.Players != players {
		c.t.Fatalf("room update: %+v, want room %s with %d players", got, id, players)
	}
}

func (s *stack) members(id string) []string {
	m, _ := s.reg.RoomMembers(context.Background(), id)
	return m
}

func TestMembersGetRoomUpdatesWhenSomebodyEntersOrLeaves(t *testing.T) {
	s := startStackSized(t, gateway.Config{}, nil, 4)
	alice, bob, carol := s.connect(t, "alice"), s.connect(t, "bob"), s.connect(t, "carol")
	id := alice.createRoom("arena")
	alice.expectNone(pb.MsgRoomUpdateNoti, 100*time.Millisecond) // alone: nothing to tell

	bob.joinRoom(id)
	alice.expectUpdate(id, 2)
	bob.expectUpdate(id, 2)
	carol.joinRoom(id)
	alice.expectUpdate(id, 3)
	bob.expectUpdate(id, 3)
	carol.expectUpdate(id, 3)

	// A member leaves: the leaver is answered with LEFT_RES, the rest is told.
	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	alice.expectUpdate(id, 2)
	carol.expectUpdate(id, 2)
	bob.expectNone(pb.MsgRoomUpdateNoti, 150*time.Millisecond)
	waitFor(t, "bob to leave the member list", func() bool { return len(s.members(id)) == 2 })

	// A member that disconnects counts as leaving.
	carol.conn.Close()
	alice.expectUpdate(id, 1)

	// The room is still open: bob can come back.
	bob.joinRoom(id)
	alice.expectUpdate(id, 2)
}

func TestCreatorLeavingClosesTheRoom(t *testing.T) {
	s := startStackSized(t, gateway.Config{}, nil, 4)
	alice, bob, carol := s.connect(t, "alice"), s.connect(t, "bob"), s.connect(t, "carol")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	carol.joinRoom(id)
	row := rowID(t, id)

	alice.send(pb.MsgLeaveRoomReq, nil)
	alice.expect(pb.MsgLeftRes)
	for _, c := range []*testClient{bob, carol} {
		if got := recv[pb.RoomInfo](c, pb.MsgRoomClosedNoti); got.Id != id {
			t.Fatalf("closed room %q, want %q", got.Id, id)
		}
	}
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Status == store.StatusInactive && r.Participants == 0 })
	waitFor(t, "the member list to be emptied", func() bool { return len(s.members(id)) == 0 })

	// Everybody is out of the room: they can leave nothing, join nothing, and
	// start over.
	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expectError(pb.ErrNotInRoom)
	bob.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: id})
	bob.expectError(pb.ErrRoomNotFound)
	list := listRooms(bob)
	if len(list) != 0 {
		t.Fatalf("the closed room is still listed: %v", list)
	}
	id2 := bob.createRoom("again")
	carol.joinRoom(id2)
	bob.expectUpdate(id2, 2)
}

func TestCreatorDisconnectingClosesTheRoom(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice, bob := s.connect(t, "alice"), s.connect(t, "bob")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	row := rowID(t, id)

	alice.conn.Close()
	bob.expect(pb.MsgRoomClosedNoti)
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Status == store.StatusInactive })
}

// While the game runs a leave packet changes nothing and gets no answer.
func TestLeaveIsIgnoredWhileThePlayersAreInTheGame(t *testing.T) {
	s := startStack(t, gateway.Config{})
	alice, bob := s.connect(t, "alice"), s.connect(t, "bob")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	row := rowID(t, id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)

	for _, c := range []*testClient{bob, alice} {
		c.send(pb.MsgLeaveRoomReq, nil)
		c.expectNone(pb.MsgLeftRes, 150*time.Millisecond)
	}
	bob.expectNone(pb.MsgRoomClosedNoti, 100*time.Millisecond)
	bob.expectNone(pb.MsgRoomUpdateNoti, 50*time.Millisecond)
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Participants == 2 && r.Status == store.StatusPlaying })
}

// The members can be connected to different lobby servers.
func TestRoomEventsReachOtherLobbyServers(t *testing.T) {
	s := startStackSized(t, gateway.Config{}, nil, 4)
	gw2 := s.addLobby("lobby-2")
	alice := s.connect(t, "alice")
	bob := dialAddr(t, gw2)
	bob.login("bob")
	carol := dialAddr(t, gw2)
	carol.login("carol")

	id := alice.createRoom("arena")
	bob.joinRoom(id)
	alice.expectUpdate(id, 2)
	bob.expectUpdate(id, 2)
	carol.joinRoom(id)
	alice.expectUpdate(id, 3)
	bob.expectUpdate(id, 3)
	carol.expectUpdate(id, 3)

	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	alice.expectUpdate(id, 2)
	carol.expectUpdate(id, 2)

	// The creator is on the first lobby server, carol on the second one.
	alice.send(pb.MsgLeaveRoomReq, nil)
	alice.expect(pb.MsgLeftRes)
	carol.expect(pb.MsgRoomClosedNoti)
	row := rowID(t, id)
	waitForRow(t, s.rooms, row, func(r store.MemoryRoom) bool { return r.Status == store.StatusInactive })
}

// listRooms asks for the room list.
func listRooms(c *testClient) []*pb.RoomInfo {
	c.t.Helper()
	c.send(pb.MsgListRoomsReq, nil)
	return recv[pb.ListRoomsRes](c, pb.MsgListRoomsRes).Rooms
}
