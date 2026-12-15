package registry

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/redis/redistest"
)

func TestRedisKeys(t *testing.T) {
	srv, err := redistest.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	r, err := OpenRedis(ctx, redis.Config{Addr: srv.Addr()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if err := r.SetUserLocation(ctx, "42", TypeLobby, "lobby-1"); err != nil {
		t.Fatal(err)
	}
	if got := srv.Hash("user:42"); !reflect.DeepEqual(got, map[string]string{"type": "lobby", "server": "lobby-1", "lobby": "lobby-1"}) {
		t.Fatalf("user:42 = %v", got)
	}
	_ = r.SetUserLocation(ctx, "42", TypeGame, "game-1")
	if got := srv.Hash("user:42"); got["type"] != "game" || got["server"] != "game-1" || got["lobby"] != "lobby-1" {
		t.Fatalf("user:42 after the move = %v", got)
	}
	_ = r.RemoveUser(ctx, "42")
	if srv.Hash("user:42") != nil {
		t.Fatal("user key survived RemoveUser")
	}

	info := ServerInfo{Type: TypeGame, Name: "game-1", Game: "sandbox", IP: "10.0.0.5", Port: 9000, MaxRooms: 1000}
	if err := r.RegisterServer(ctx, info); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"type": "game", "name": "game-1", "game": "sandbox", "ip": "10.0.0.5", "port": "9000", "max_rooms": "1000", "rooms": "0"}
	if got := srv.Hash("server:game:game-1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("server hash = %v", got)
	}
	if got := srv.Set("servers:game"); !reflect.DeepEqual(got, []string{"game-1"}) {
		t.Fatalf("servers:game = %v", got)
	}
	if err := r.DeregisterServer(ctx, TypeGame, "game-1"); err != nil {
		t.Fatal(err)
	}
	if srv.Hash("server:game:game-1") != nil || len(srv.Set("servers:game")) != 0 {
		t.Fatal("server entry survived DeregisterServer")
	}
}

func TestAsyncAppliesInOrderAndFlushes(t *testing.T) {
	m := NewMemory()
	a := NewAsync(m, 16, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.Run(ctx) }()

	a.SetUserLocation("7", TypeLobby, "l1")
	a.SetUserLocation("7", TypeGame, "g1")
	a.SetUserLocation("8", TypeLobby, "l1")
	a.RemoveUser("8")
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
	if l, _ := m.User("7"); l != (Location{Type: TypeGame, Server: "g1", Lobby: "l1"}) {
		t.Fatalf("user 7 = %+v", l)
	}
	if _, ok := m.User("8"); ok {
		t.Fatal("user 8 should have been removed")
	}
}

func TestAsyncDropsWhenFull(t *testing.T) {
	a := NewAsync(NewMemory(), 1, nil) // not running
	a.SetUserLocation("1", TypeLobby, "l")
	a.SetUserLocation("2", TypeLobby, "l") // dropped, must not block
}

// contract runs the same scenario against every Registry implementation, so
// the in-memory one the tests use behaves like the Redis one.
func contract(t *testing.T, reg Registry) {
	t.Helper()
	ctx := context.Background()

	// User locations and the way back to the lobby.
	if _, ok, err := reg.GetUserLocation(ctx, "u1"); err != nil || ok {
		t.Fatalf("unknown user: ok=%v err=%v", ok, err)
	}
	if err := reg.ReturnToLobby(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := reg.GetUserLocation(ctx, "u1"); ok {
		t.Fatal("ReturnToLobby must not create an unknown user")
	}
	_ = reg.SetUserLocation(ctx, "u1", TypeLobby, "lobby-a")
	_ = reg.SetUserLocation(ctx, "u1", TypeGame, "game-1")
	if l, ok, _ := reg.GetUserLocation(ctx, "u1"); !ok || l != (Location{Type: TypeGame, Server: "game-1", Lobby: "lobby-a"}) {
		t.Fatalf("in game: %+v ok=%v", l, ok)
	}
	if err := reg.ReturnToLobby(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if l, _, _ := reg.GetUserLocation(ctx, "u1"); l != (Location{Type: TypeLobby, Server: "lobby-a", Lobby: "lobby-a"}) {
		t.Fatalf("back in the lobby: %+v", l)
	}
	_ = reg.RemoveUser(ctx, "u1")
	if _, ok, _ := reg.GetUserLocation(ctx, "u1"); ok {
		t.Fatal("user survived RemoveUser")
	}

	// Game servers and their room counts.
	_ = reg.RegisterServer(ctx, ServerInfo{Type: TypeGame, Name: "g2", IP: "10.0.0.2", Port: 9002, MaxRooms: 5})
	_ = reg.RegisterServer(ctx, ServerInfo{Type: TypeGame, Name: "g1", IP: "10.0.0.1", Port: 9001, MaxRooms: 7})
	_ = reg.RegisterServer(ctx, ServerInfo{Type: TypeLobby, Name: "l1", IP: "10.0.0.9", Port: 1})
	_ = reg.SetServerRooms(ctx, TypeGame, "g2", 3)
	list, err := reg.ListServers(ctx, TypeGame)
	if err != nil {
		t.Fatal(err)
	}
	want := []ServerInfo{
		{Type: TypeGame, Name: "g1", IP: "10.0.0.1", Port: 9001, MaxRooms: 7},
		{Type: TypeGame, Name: "g2", IP: "10.0.0.2", Port: 9002, MaxRooms: 5, Rooms: 3},
	}
	if !reflect.DeepEqual(list, want) {
		t.Fatalf("ListServers = %+v", list)
	}
	if i, ok, _ := reg.GetServer(ctx, TypeGame, "g2"); !ok || i.Rooms != 3 {
		t.Fatalf("GetServer = %+v ok=%v", i, ok)
	}
	_ = reg.DeregisterServer(ctx, TypeGame, "g2")
	// A late room-count update for a deregistered server must not bring it back.
	_ = reg.SetServerRooms(ctx, TypeGame, "g2", 4)
	if list, _ := reg.ListServers(ctx, TypeGame); len(list) != 1 || list[0].Name != "g1" {
		t.Fatalf("after deregistering g2: %+v", list)
	}
	if _, ok, _ := reg.GetServer(ctx, TypeGame, "g2"); ok {
		t.Fatal("deregistered server is still found")
	}

	// Waiting-room members.
	_ = reg.AddRoomMember(ctx, "9", "bob")
	_ = reg.AddRoomMember(ctx, "9", "alice")
	_ = reg.AddRoomMember(ctx, "9", "alice")
	if m, _ := reg.RoomMembers(ctx, "9"); !reflect.DeepEqual(m, []string{"alice", "bob"}) {
		t.Fatalf("members = %v", m)
	}
	_ = reg.RemoveRoomMember(ctx, "9", "alice")
	_ = reg.RemoveRoomMember(ctx, "9", "bob")
	if m, _ := reg.RoomMembers(ctx, "9"); len(m) != 0 {
		t.Fatalf("members after everyone left = %v", m)
	}

	// Lobby inbox: first in, first out; empty means ok=false.
	if _, ok, err := reg.PopNotice(ctx, "l1"); ok || err != nil {
		t.Fatalf("empty inbox: ok=%v err=%v", ok, err)
	}
	n1 := Notice{Player: "a", RoomID: "5", RoomName: "한글 방", Players: 2, Max: 4}
	n2 := Notice{Player: "b", RoomID: "5", Players: 2, Max: 4}
	_ = reg.PushNotice(ctx, "l1", n1)
	_ = reg.PushNotice(ctx, "l1", n2)
	if got, ok, _ := reg.PopNotice(ctx, "l1"); !ok || got != n1 {
		t.Fatalf("first notice = %+v ok=%v", got, ok)
	}
	if got, ok, _ := reg.PopNotice(ctx, "l1"); !ok || got != n2 {
		t.Fatalf("second notice = %+v ok=%v", got, ok)
	}
	if _, ok, _ := reg.PopNotice(ctx, "l1"); ok {
		t.Fatal("inbox should be empty")
	}
	if _, ok, _ := reg.PopNotice(ctx, "l2"); ok {
		t.Fatal("another lobby's inbox must be separate")
	}
}

func TestContractMemory(t *testing.T) { contract(t, NewMemory()) }

func TestContractRedis(t *testing.T) {
	srv, err := redistest.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	r, err := OpenRedis(context.Background(), redis.Config{Addr: srv.Addr()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	contract(t, r)
	if srv.Hash("server:game:g2") != nil && srv.Hash("server:game:g2")["ip"] != "" {
		t.Fatal("deregistered server left its fields behind")
	}
}

func TestRedisRoomAndInboxKeys(t *testing.T) {
	srv, _ := redistest.Start()
	defer srv.Close()
	ctx := context.Background()
	r, _ := OpenRedis(ctx, redis.Config{Addr: srv.Addr()})
	defer r.Close()
	_ = r.AddRoomMember(ctx, "12", "alice")
	if got := srv.Set("room:12:members"); !reflect.DeepEqual(got, []string{"alice"}) {
		t.Fatalf("room:12:members = %v", got)
	}
	_ = r.PushNotice(ctx, "lobby-2", Notice{Player: "bob", RoomID: "12"})
	if got := srv.List("lobby:lobby-2:inbox"); len(got) != 1 {
		t.Fatalf("inbox = %v", got)
	}
}

func TestAsyncDoSeesEarlierWrites(t *testing.T) {
	m := NewMemory()
	a := NewAsync(m, 16, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.Run(ctx) }()
	defer func() { cancel(); <-done }()

	a.AddRoomMember("3", "alice")
	a.AddRoomMember("3", "bob")
	a.RemoveRoomMember("3", "bob")
	got := make(chan []string, 1)
	if !a.Do(func(ctx context.Context, reg Registry) {
		l, _ := reg.RoomMembers(ctx, "3")
		got <- l
	}) {
		t.Fatal("Do rejected the job")
	}
	select {
	case l := <-got:
		if !reflect.DeepEqual(l, []string{"alice"}) {
			t.Fatalf("the job saw %v", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("job did not run")
	}
}

func TestAsyncDoRejectsWhenFull(t *testing.T) {
	a := NewAsync(NewMemory(), 1, nil) // not running
	if !a.Do(func(context.Context, Registry) {}) {
		t.Fatal("first job should queue")
	}
	if a.Do(func(context.Context, Registry) {}) {
		t.Fatal("second job should be rejected")
	}
}

func TestGameRoomAndPaidAreKept(t *testing.T) {
	ctx := context.Background()
	reg := NewMemory()
	_ = reg.SetUserLocation(ctx, "u1", TypeLobby, "lobby-a")
	_ = reg.SetUserGame(ctx, "u1", "game-1", "42")
	_ = reg.SetUserPaid(ctx, "u1", "42")
	l, _, _ := reg.GetUserLocation(ctx, "u1")
	if l != (Location{Type: TypeGame, Server: "game-1", Lobby: "lobby-a", Room: "42", Paid: "42"}) {
		t.Fatalf("location: %+v", l)
	}
	// Logging in again while in a game keeps the game, and only notes the lobby server.
	_ = reg.EnterLobby(ctx, "u1", "lobby-b")
	l, _, _ = reg.GetUserLocation(ctx, "u1")
	if l.Type != TypeGame || l.Server != "game-1" || l.Lobby != "lobby-b" || l.Room != "42" {
		t.Fatalf("after login: %+v", l)
	}
	// In the lobby, a login is a plain move to that lobby.
	_ = reg.ReturnToLobby(ctx, "u1")
	_ = reg.EnterLobby(ctx, "u1", "lobby-c")
	if l, _, _ = reg.GetUserLocation(ctx, "u1"); l.Type != TypeLobby || l.Server != "lobby-c" || l.Lobby != "lobby-c" {
		t.Fatalf("lobby login: %+v", l)
	}
}
