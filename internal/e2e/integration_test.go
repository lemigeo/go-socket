//go:build integration

package e2e

// Integration tests: the whole stack (gateway, lobby servers, game servers) on
// a real Redis, and with -tags mysql also on a real MySQL.
//
//	go test -tags integration ./internal/e2e                       # real Redis, rooms in memory
//	GOSOCKET_TEST_DSN='user:pass@tcp(127.0.0.1:4406)/go_socket' \
//	    go test -tags 'integration mysql' ./internal/e2e           # real Redis and MySQL
//
// Environment:
//
//	GOSOCKET_TEST_REDIS           host:port, default 127.0.0.1:6379
//	GOSOCKET_TEST_REDIS_DB        database number, default 15
//	GOSOCKET_TEST_REDIS_PASSWORD  optional
//	GOSOCKET_TEST_DSN             MySQL DSN (mysql tag only)
//
// The tests start their own servers with names and player IDs made unique per
// run, and remove what they leave in Redis. A test is skipped when the Redis
// database already lists game servers, because the lobby would pick one of
// those; use an empty database (the default is number 15). Rooms stay in
// MySQL as inactive rows.

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

type itEnv struct {
	*stack
	real registry.Registry
	db   roomDB
	run  int64

	users   []string
	rooms_  []uint64
	lobbies []string
	games   []string
	nextID  int64
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// startIntegration starts a gateway, one lobby server and one game server on
// the real stores. Servers it starts later are stopped with the test.
func startIntegration(t *testing.T, capacity int) *itEnv {
	t.Helper()
	db, _ := strconv.Atoi(envOr("GOSOCKET_TEST_REDIS_DB", "15"))
	cfg := redis.Config{
		Addr: envOr("GOSOCKET_TEST_REDIS", "127.0.0.1:6379"), DB: db,
		Password: os.Getenv("GOSOCKET_TEST_REDIS_PASSWORD"),
	}
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelPing()
	reg, err := registry.OpenRedis(pingCtx, cfg)
	if err != nil {
		t.Fatalf("integration tests need a Redis: %v", err)
	}
	t.Cleanup(func() { reg.Close() }) // runs last

	if list, err := reg.ListServers(pingCtx, registry.TypeGame); err != nil || len(list) > 0 {
		reg.Close()
		t.Skipf("Redis db %d already lists game servers %v (%v): point GOSOCKET_TEST_REDIS_DB at an empty database", db, list, err)
	}

	rooms := openRoomDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	e := &itEnv{
		stack: &stack{t: t, ctx: ctx, capacity: capacity, regIface: reg, roomsIface: rooms},
		real:  reg, db: rooms, run: time.Now().UnixNano() / 1000 % 1_000_000_000,
	}
	t.Cleanup(e.cleanup)
	t.Cleanup(cancel) // runs first: the servers stop before the cleanup

	e.addGame("game-1", nil)
	e.gwAddr = e.addLobbyServer("lobby-1")
	return e
}

// addGame starts a game server with a run-unique name and returns that name.
func (e *itEnv) addGame(suffix string, mutate func(*gamehost.Config)) string {
	name := fmt.Sprintf("it%d-%s", e.run, suffix)
	e.games = append(e.games, name)
	stop := e.addGameServer(name, mutate)
	if e.stopGame == nil {
		e.stopGame = stop // the first one, for the tests that remove it
	}
	return name
}

// addLobbyServer starts a lobby server and a gateway in front of it. It
// returns the gateway's address.
func (e *itEnv) addLobbyServer(suffix string) string {
	name := fmt.Sprintf("it%d-%s", e.run, suffix)
	e.lobbies = append(e.lobbies, name)
	return e.addLobby(name)
}

// player returns a new player ID, unique to this run, and remembers it for the
// cleanup. The IDs are numbers, so the room's creator column holds the real ID.
func (e *itEnv) player() string {
	e.nextID++
	id := strconv.FormatInt(8_000_000_000_000+e.run*100+e.nextID, 10)
	e.users = append(e.users, id)
	return id
}

// newRoom has c create a room and remembers it for the cleanup.
func (e *itEnv) newRoom(c *testClient, name string) (id string, row uint64) {
	e.t.Helper()
	id = c.createRoom(name)
	row = rowID(e.t, id)
	e.rooms_ = append(e.rooms_, row)
	return id, row
}

func (e *itEnv) cleanup() {
	ctx := context.Background()
	time.Sleep(300 * time.Millisecond) // the servers have been told to stop
	for _, row := range e.rooms_ {
		id := strconv.FormatUint(row, 10)
		if members, err := e.real.RoomMembers(ctx, id); err == nil {
			for _, m := range members {
				e.real.RemoveRoomMember(ctx, id, m)
			}
		}
		e.db.Reopen(ctx, row)  // a playing room goes back to waiting ...
		e.db.Disband(ctx, row) // ... and then inactive
	}
	for _, u := range e.users {
		e.real.RemoveUser(ctx, u)
	}
	for _, l := range e.lobbies {
		for {
			if _, ok, err := e.real.PopNotice(ctx, l); err != nil || !ok {
				break
			}
		}
	}
	for _, g := range e.games {
		e.real.DeregisterServer(ctx, registry.TypeGame, g)
	}
}

// where returns the user's place in Redis.
func (e *itEnv) where(user string) registry.Location {
	loc, _, err := e.real.GetUserLocation(context.Background(), user)
	if err != nil {
		e.t.Fatal(err)
	}
	return loc
}

func (e *itEnv) waitWhere(user, typ string) registry.Location {
	e.t.Helper()
	var loc registry.Location
	waitFor(e.t, user+" to be at "+typ, func() bool { loc = e.where(user); return loc.Type == typ })
	return loc
}

func (e *itEnv) waitRow(row uint64, status uint8, participants uint32) {
	e.t.Helper()
	var st uint8
	var n uint32
	waitFor(e.t, fmt.Sprintf("room %d to have status %d and %d participants", row, status, participants), func() bool {
		st, n = e.db.row(e.t, row)
		return st == status && n == participants
	})
}

func (e *itEnv) members(id string) []string {
	m, _ := e.real.RoomMembers(context.Background(), id)
	return m
}

func (e *itEnv) gameRoomCount(name string) int {
	list, _ := e.real.ListServers(context.Background(), registry.TypeGame)
	for _, i := range list {
		if i.Name == name {
			return i.Rooms
		}
	}
	return -1
}

func TestIntegrationGameServerIsRegistered(t *testing.T) {
	e := startIntegration(t, 4)
	list, err := e.real.ListServers(context.Background(), registry.TypeGame)
	if err != nil || len(list) != 1 {
		t.Fatalf("servers: %v %v", list, err)
	}
	if g := list[0]; g.Name != e.games[0] || g.IP != "127.0.0.1" || g.Port == 0 || g.Rooms != 0 {
		t.Fatalf("registered: %+v", g)
	}
}

// Create, join, start, move, enter: what the clients see, and what is left in
// the room table and in Redis at each step.
func TestIntegrationStartGame(t *testing.T) {
	e := startIntegration(t, 4)
	aliceID, bobID, carolID := e.player(), e.player(), e.player()
	alice, bob, carol := e.connect(t, aliceID), e.connect(t, bobID), e.connect(t, carolID)

	for _, id := range []string{aliceID, bobID, carolID} {
		if loc := e.waitWhere(id, registry.TypeLobby); loc.Server != e.lobbies[0] {
			t.Fatalf("%s is at %+v", id, loc)
		}
	}

	id, row := e.newRoom(alice, "통합 테스트 방")
	e.waitRow(row, store.StatusActive, 1)
	bob.joinRoom(id)
	alice.expectUpdate(id, 2)
	bob.expectUpdate(id, 2)
	e.waitRow(row, store.StatusActive, 2)
	waitFor(t, "two room members in Redis", func() bool { return len(e.members(id)) == 2 })

	// Starting by somebody who is not the creator changes nothing.
	bob.send(pb.MsgStartGameReq, nil)
	bob.expectError(pb.ErrNotRoomOwner)
	if st, _ := e.db.row(t, row); st != store.StatusActive {
		t.Fatalf("status %d after a refused start", st)
	}

	alice.send(pb.MsgStartGameReq, nil)
	for _, c := range []*testClient{alice, bob} {
		if m := recv[pb.RoomInfo](c, pb.MsgMoveToRoomNoti); m.Id != id || m.Players != 2 {
			t.Fatalf("move notice: %+v", m)
		}
	}
	for _, p := range []string{aliceID, bobID} {
		loc := e.waitWhere(p, registry.TypeGame)
		if loc.Server != e.games[0] || loc.Lobby != e.lobbies[0] {
			t.Fatalf("%s is at %+v", p, loc)
		}
	}
	e.waitRow(row, store.StatusPlaying, 2)
	waitFor(t, "the game server's room count", func() bool { return e.gameRoomCount(e.games[0]) == 1 })

	// Only the attendees get in; anybody else is sent back to the lobby.
	alice.enterGame()
	if res := bob.enterGame(); len(res.Players) != 2 {
		t.Fatalf("bob sees %d players", len(res.Players))
	}
	carol.send(pb.MsgEnterGameReq, nil)
	carol.expectError(pb.ErrNotAttendee)
	if loc := e.waitWhere(carolID, registry.TypeLobby); loc.Server != e.lobbies[0] {
		t.Fatalf("carol is at %+v", loc)
	}
}

// Room updates for everybody, the creator closing the room, and the lobby
// ignoring a leave once the game has started.
func TestIntegrationRoomEvents(t *testing.T) {
	e := startIntegration(t, 4)
	aliceID, bobID, carolID := e.player(), e.player(), e.player()
	alice, bob, carol := e.connect(t, aliceID), e.connect(t, bobID), e.connect(t, carolID)

	id, row := e.newRoom(alice, "events")
	bob.joinRoom(id)
	carol.joinRoom(id)
	alice.expectUpdate(id, 2)
	alice.expectUpdate(id, 3)
	bob.expectUpdate(id, 2)
	bob.expectUpdate(id, 3)
	carol.expectUpdate(id, 3)
	e.waitRow(row, store.StatusActive, 3)

	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	alice.expectUpdate(id, 2)
	carol.expectUpdate(id, 2)
	e.waitRow(row, store.StatusActive, 2)
	waitFor(t, "bob to leave the member list", func() bool { return len(e.members(id)) == 2 })

	// The creator leaves: the room closes for everybody.
	alice.send(pb.MsgLeaveRoomReq, nil)
	alice.expect(pb.MsgLeftRes)
	if got := recv[pb.RoomInfo](carol, pb.MsgRoomClosedNoti); got.Id != id {
		t.Fatalf("closed room %q", got.Id)
	}
	e.waitRow(row, store.StatusInactive, 0)
	waitFor(t, "the member list to be emptied", func() bool { return len(e.members(id)) == 0 })
	bob.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: id})
	bob.expectError(pb.ErrRoomNotFound)
	if list := listRooms(bob); len(list) != 0 {
		for _, r := range list {
			if r.Id == id {
				t.Fatalf("the closed room is listed: %v", list)
			}
		}
	}

	// A room whose game has started ignores the leave packet.
	id2, row2 := e.newRoom(bob, "playing")
	carol.joinRoom(id2)
	bob.send(pb.MsgStartGameReq, nil)
	bob.expect(pb.MsgMoveToRoomNoti)
	carol.expect(pb.MsgMoveToRoomNoti)
	for _, c := range []*testClient{carol, bob} {
		c.send(pb.MsgLeaveRoomReq, nil)
		c.expectNone(pb.MsgLeftRes, 300*time.Millisecond)
	}
	e.waitRow(row2, store.StatusPlaying, 2)
}

// A disconnect counts as leaving: the creator's closes the room.
func TestIntegrationDisconnects(t *testing.T) {
	e := startIntegration(t, 4)
	alice, bob, carol := e.connect(t, e.player()), e.connect(t, e.player()), e.connect(t, e.player())
	id, row := e.newRoom(alice, "disconnects")
	bob.joinRoom(id)
	carol.joinRoom(id)
	e.waitRow(row, store.StatusActive, 3)

	carol.conn.Close()
	alice.expectUpdate(id, 2)
	e.waitRow(row, store.StatusActive, 2)

	alice.conn.Close()
	bob.expect(pb.MsgRoomClosedNoti)
	e.waitRow(row, store.StatusInactive, 0)
}

// Players on a second lobby server are reached through its Redis inbox, and
// the room table is shared.
func TestIntegrationTwoLobbyServers(t *testing.T) {
	e := startIntegration(t, 4)
	gw2 := e.addLobbyServer("lobby-2")
	aliceID, bobID := e.player(), e.player()
	alice := e.connect(t, aliceID)
	bob := dialAddr(t, gw2)
	bob.login(bobID)

	id, row := e.newRoom(alice, "two lobbies")
	bob.joinRoom(id)
	alice.expectUpdate(id, 2)
	bob.expectUpdate(id, 2)
	if loc := e.waitWhere(bobID, registry.TypeLobby); loc.Server != e.lobbies[1] {
		t.Fatalf("bob is at %+v", loc)
	}

	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	if m := recv[pb.RoomInfo](bob, pb.MsgMoveToRoomNoti); m.Id != id {
		t.Fatalf("move notice: %+v", m)
	}
	if loc := e.waitWhere(bobID, registry.TypeGame); loc.Lobby != e.lobbies[1] || loc.Server != e.games[0] {
		t.Fatalf("bob is at %+v", loc)
	}
	alice.enterGame()
	bob.enterGame()
	e.waitRow(row, store.StatusPlaying, 2)

	// A second room is closed by its creator on the first lobby server.
	carolID := e.player()
	carol := dialAddr(t, gw2)
	carol.login(carolID)
	id2, row2 := e.newRoom(carol, "closing")
	dave := e.connect(t, e.player())
	dave.joinRoom(id2)
	carol.expectUpdate(id2, 2)
	carol.send(pb.MsgLeaveRoomReq, nil)
	carol.expect(pb.MsgLeftRes)
	dave.expect(pb.MsgRoomClosedNoti)
	e.waitRow(row2, store.StatusInactive, 0)
}

// The lobby asks the game server with the fewest rooms first.
func TestIntegrationLeastBusyGameServerIsChosen(t *testing.T) {
	e := startIntegration(t, 4)
	second := e.addGame("game-2", nil)

	a1, a2 := e.player(), e.player()
	alice, bob := e.connect(t, a1), e.connect(t, a2)
	id, _ := e.newRoom(alice, "first")
	bob.joinRoom(id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)
	first := e.waitWhere(a1, registry.TypeGame).Server
	waitFor(t, "the room count of "+first, func() bool { return e.gameRoomCount(first) == 1 })

	c1, c2 := e.player(), e.player()
	carol, dave := e.connect(t, c1), e.connect(t, c2)
	id2, _ := e.newRoom(carol, "second")
	dave.joinRoom(id2)
	carol.send(pb.MsgStartGameReq, nil)
	carol.expect(pb.MsgMoveToRoomNoti)
	dave.expect(pb.MsgMoveToRoomNoti)
	other := e.waitWhere(c1, registry.TypeGame).Server
	if other == first {
		t.Fatalf("both games went to %s (%s was free)", first, second)
	}
}

// Without a game server the start fails and the room can be started later.
func TestIntegrationStartWithoutGameServer(t *testing.T) {
	e := startIntegration(t, 4)
	e.stopGame()
	waitFor(t, "the game server to deregister", func() bool {
		list, _ := e.real.ListServers(context.Background(), registry.TypeGame)
		return len(list) == 0
	})
	alice := e.connect(t, e.player())
	_, row := e.newRoom(alice, "nobody home")
	alice.send(pb.MsgStartGameReq, nil)
	alice.expectError(pb.ErrNoGameServer)
	e.waitRow(row, store.StatusActive, 1)
}
