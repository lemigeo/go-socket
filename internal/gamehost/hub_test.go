package gamehost

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
)

// These tests talk to a real game server over TCP in the frames the lobby
// server and the gateway use, without either of them.

type harness struct {
	t    *testing.T
	reg  *registry.Memory
	addr string
}

func startGame(t *testing.T, mutate func(*Config)) *harness {
	t.Helper()
	reg := registry.NewMemory()
	cfg := Config{Game: newFakeGame("fake"), ListenAddr: "127.0.0.1:0", TickRate: 50, MaxRoomPlayers: 4, Name: "g1", AdvertiseIP: "127.0.0.1", Registry: reg}
	if mutate != nil {
		mutate(&cfg)
	}
	s := NewServer(cfg)
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	h := &harness{t: t, reg: reg, addr: s.Addr().String()}
	h.waitFor("the game server to register", func() bool { _, ok := reg.Server(registry.TypeGame, "g1"); return ok })
	return h
}

func (h *harness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *harness) rooms() int { i, _ := h.reg.Server(registry.TypeGame, "g1"); return i.Rooms }

// peer is one connection to the game server, as a lobby server or a gateway.
type peer struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader
}

func (h *harness) dial() *peer {
	c, err := net.Dial("tcp", h.addr)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { c.Close() })
	return &peer{t: h.t, c: c, br: bufio.NewReader(c)}
}

func (p *peer) send(f link.Frame) {
	p.t.Helper()
	if err := link.WriteFrame(p.c, f); err != nil {
		p.t.Fatal(err)
	}
}

// next returns the next frame, or false if none arrives within d.
func (p *peer) next(d time.Duration) (link.Frame, bool) {
	_ = p.c.SetReadDeadline(time.Now().Add(d))
	f, err := link.ReadFrame(p.br)
	return f, err == nil
}

// create sends a create-room request and returns the status byte.
func (p *peer) create(req link.CreateRoom) byte {
	p.t.Helper()
	if req.Game == "" {
		req.Game = "fake" // the game the harness runs
	}
	p.send(link.Frame{Kind: link.KindCreateRoom, Session: 1, Payload: req.Marshal()})
	f, ok := p.next(2 * time.Second)
	if !ok || f.Kind != link.KindCreateRoomRes || len(f.Payload) != 1 {
		p.t.Fatalf("no create answer: %+v ok=%v", f, ok)
	}
	return f.Payload[0]
}

// enter asks to seat a player on the given session.
func (p *peer) enter(session uint64, player string) {
	p.t.Helper()
	p.send(link.Frame{Kind: link.KindEnter, Session: session, Payload: link.Enter{PlayerID: player}.Marshal()})
}

// frames collects what arrives for a while.
func (p *peer) frames(d time.Duration) []link.Frame {
	var out []link.Frame
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f, ok := p.next(time.Until(end)); ok {
			out = append(out, f)
		}
	}
	return out
}

func hasMsg(fs []link.Frame, session uint64, id uint16) bool {
	for _, f := range fs {
		if f.Kind == link.KindData && f.Session == session && f.MsgID == id {
			return true
		}
	}
	return false
}

func hasKind(fs []link.Frame, session uint64, k link.Kind) bool {
	for _, f := range fs {
		if f.Kind == k && f.Session == session {
			return true
		}
	}
	return false
}

func TestCreateRoomIsValidatedBeforeAnythingChanges(t *testing.T) {
	h := startGame(t, nil)
	lobby := h.dial()
	long := strings.Repeat("x", maxRoomIDLen+1)
	for name, req := range map[string]link.CreateRoom{
		"no room id":         {Attendees: []string{"a"}},
		"room id too long":   {RoomID: long, Attendees: []string{"a"}},
		"no attendees":       {RoomID: "r"},
		"too many attendees": {RoomID: "r", MaxPlayers: 2, Attendees: []string{"a", "b", "c"}},
		"more than the game server allows": {RoomID: "r", MaxPlayers: 9,
			Attendees: []string{"a", "b", "c", "d", "e"}},
		"duplicate attendee": {RoomID: "r", Attendees: []string{"a", "a"}},
		"empty attendee":     {RoomID: "r", Attendees: []string{"a", ""}},
		"attendee too long":  {RoomID: "r", Attendees: []string{strings.Repeat("p", maxPlayerIDLen+1)}},
	} {
		if st := lobby.create(req); st != link.CreateBad {
			t.Errorf("%s: status %d, want %d", name, st, link.CreateBad)
		}
	}
	// A frame that is not a CreateRoom at all.
	lobby.send(link.Frame{Kind: link.KindCreateRoom, Session: 5, Payload: []byte{1, 2, 3}})
	if f, ok := lobby.next(2 * time.Second); !ok || f.Session != 5 || f.Payload[0] != link.CreateBad {
		t.Errorf("garbage payload: %+v ok=%v", f, ok)
	}
	time.Sleep(50 * time.Millisecond)
	if h.rooms() != 0 {
		t.Fatalf("%d rooms exist after nothing but bad requests", h.rooms())
	}
}

func TestCreateRoomIsIdempotentAndRefusesConflicts(t *testing.T) {
	h := startGame(t, func(c *Config) { c.MaxRooms = 2 })
	lobby := h.dial()
	req := link.CreateRoom{RoomID: "r1", RoomName: "arena", MaxPlayers: 4, Attendees: []string{"a", "b"}}
	if st := lobby.create(req); st != link.CreateOK {
		t.Fatalf("first request: %d", st)
	}
	// A retry (the answer got lost) is fine, in any attendee order.
	retry := req
	retry.Attendees = []string{"b", "a"}
	if st := lobby.create(retry); st != link.CreateOK {
		t.Fatalf("retry: %d", st)
	}
	// The same ID for other players is a conflict, not a second room.
	other := req
	other.Attendees = []string{"a", "c"}
	if st := lobby.create(other); st != link.CreateConflict {
		t.Fatalf("other attendees: %d", st)
	}
	h.waitFor("one room", func() bool { return h.rooms() == 1 })

	if st := lobby.create(link.CreateRoom{RoomID: "r2", Attendees: []string{"x"}}); st != link.CreateOK {
		t.Fatalf("second room: %d", st)
	}
	if st := lobby.create(link.CreateRoom{RoomID: "r3", Attendees: []string{"y"}}); st != link.CreateFull {
		t.Fatalf("third room on a server with MaxRooms 2: %d", st)
	}
	h.waitFor("two rooms", func() bool { return h.rooms() == 2 })
	time.Sleep(50 * time.Millisecond)
	if h.rooms() != 2 {
		t.Fatalf("rooms = %d after a refused request", h.rooms())
	}
}

// Only a player that is on the list gets in; everyone else is turned away
// without disturbing the players inside.
func TestOnlyAttendeesEnter(t *testing.T) {
	h := startGame(t, nil)
	lobby, gw := h.dial(), h.dial()
	_ = h.reg.SetUserLocation(context.Background(), "eve", registry.TypeLobby, "lobby-1")
	_ = h.reg.SetUserLocation(context.Background(), "eve", registry.TypeGame, "g1") // stale: says g1
	if st := lobby.create(link.CreateRoom{RoomID: "r1", RoomName: "arena", MaxPlayers: 4, Attendees: []string{"alice"}}); st != link.CreateOK {
		t.Fatalf("create: %d", st)
	}

	gw.enter(1, "eve")
	fs := gw.frames(300 * time.Millisecond)
	if !hasMsg(fs, 1, pb.MsgMoveToLobbyNoti) || !hasKind(fs, 1, link.KindLeave) {
		t.Fatalf("eve was not turned away properly: %+v", fs)
	}
	if hasMsg(fs, 1, pb.MsgEnterGameRes) {
		t.Fatal("eve got in")
	}
	h.waitFor("eve's place to go back to the lobby", func() bool {
		l, _ := h.reg.User("eve")
		return l.Type == registry.TypeLobby && l.Server == "lobby-1"
	})

	gw.enter(2, "alice")
	if fs := gw.frames(300 * time.Millisecond); !hasMsg(fs, 2, pb.MsgEnterGameRes) {
		t.Fatalf("alice did not get in: %+v", fs)
	}

	// Entering a room that does not exist (no reservation at all).
	gw.enter(3, "nobody")
	if fs := gw.frames(300 * time.Millisecond); !hasMsg(fs, 3, pb.MsgMoveToLobbyNoti) {
		t.Fatalf("an unknown player was not turned away: %+v", fs)
	}
}

// A player seated once cannot be seated again from another connection, and
// that attempt must not move them out of the game in Redis.
func TestSecondEntryOfASeatedPlayerChangesNothing(t *testing.T) {
	h := startGame(t, nil)
	lobby, gw1, gw2 := h.dial(), h.dial(), h.dial()
	_ = h.reg.SetUserLocation(context.Background(), "alice", registry.TypeLobby, "lobby-1")
	_ = h.reg.SetUserLocation(context.Background(), "alice", registry.TypeGame, "g1")
	lobby.create(link.CreateRoom{RoomID: "r1", Attendees: []string{"alice"}})

	gw1.enter(1, "alice")
	if fs := gw1.frames(200 * time.Millisecond); !hasMsg(fs, 1, pb.MsgEnterGameRes) {
		t.Fatalf("first entry: %+v", fs)
	}
	for _, p := range []*peer{gw1, gw2} {
		p.enter(9, "alice")
		fs := p.frames(200 * time.Millisecond)
		if !hasMsg(fs, 9, pb.MsgErrorRes) || hasMsg(fs, 9, pb.MsgMoveToLobbyNoti) || hasKind(fs, 9, link.KindLeave) {
			t.Fatalf("second entry should only be an error: %+v", fs)
		}
	}
	if l, _ := h.reg.User("alice"); l.Type != registry.TypeGame {
		t.Fatalf("alice is at %+v after refused second entries", l)
	}
}

// A newer reservation replaces an older one, and the room that was left
// without anybody to wait for is closed.
func TestNewReservationReplacesTheOld(t *testing.T) {
	h := startGame(t, nil)
	lobby, gw := h.dial(), h.dial()
	lobby.create(link.CreateRoom{RoomID: "old", Attendees: []string{"alice"}})
	h.waitFor("the first room", func() bool { return h.rooms() == 1 })
	lobby.create(link.CreateRoom{RoomID: "new", RoomName: "n", Attendees: []string{"alice", "bob"}})
	h.waitFor("only the new room", func() bool { return h.rooms() == 1 })

	gw.enter(1, "alice")
	var res pb.JoinedRes
	for _, f := range gw.frames(300 * time.Millisecond) {
		if f.Kind == link.KindData && f.MsgID == pb.MsgEnterGameRes {
			if err := pb.Unmarshal(f.Payload, &res); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res.Room == nil || res.Room.Id != "new" {
		t.Fatalf("alice entered %+v, want room new", res.Room)
	}
}

// The room stays while somebody is inside or may still come, and goes when
// the last player leaves and nobody is left to wait for.
func TestRoomClosesWhenEmptyAndNobodyIsExpected(t *testing.T) {
	h := startGame(t, nil)
	lobby, gw := h.dial(), h.dial()
	lobby.create(link.CreateRoom{RoomID: "r", Attendees: []string{"alice", "bob"}})
	gw.enter(1, "alice")
	gw.frames(100 * time.Millisecond)
	gw.send(link.Frame{Kind: link.KindLeave, Session: 1})
	time.Sleep(100 * time.Millisecond)
	if h.rooms() != 1 {
		t.Fatalf("rooms = %d: the room closed although bob may still come", h.rooms())
	}
	gw.enter(2, "bob")
	gw.frames(100 * time.Millisecond)
	gw.send(link.Frame{Kind: link.KindDisconnect, Session: 2})
	h.waitFor("the room to close", func() bool { return h.rooms() == 0 })
}

func TestReservationEndsAfterTheTTL(t *testing.T) {
	h := startGame(t, func(c *Config) { c.ReserveTTL = 200 * time.Millisecond })
	lobby, gw := h.dial(), h.dial()
	for _, p := range []string{"alice", "bob"} {
		_ = h.reg.SetUserLocation(context.Background(), p, registry.TypeLobby, "lobby-1")
		_ = h.reg.SetUserLocation(context.Background(), p, registry.TypeGame, "g1")
	}
	lobby.create(link.CreateRoom{RoomID: "r", Attendees: []string{"alice", "bob"}})
	gw.enter(1, "alice")
	gw.frames(50 * time.Millisecond)

	h.waitFor("bob's place to go back to the lobby", func() bool {
		l, _ := h.reg.User("bob")
		return l.Type == registry.TypeLobby
	})
	if l, _ := h.reg.User("alice"); l.Type != registry.TypeGame {
		t.Fatalf("alice (inside) was moved: %+v", l)
	}
	gw.enter(2, "bob")
	if fs := gw.frames(200 * time.Millisecond); !hasMsg(fs, 2, pb.MsgMoveToLobbyNoti) {
		t.Fatalf("a late entry was accepted: %+v", fs)
	}
	if h.rooms() != 1 {
		t.Fatalf("rooms = %d, alice is still inside", h.rooms())
	}
}

func TestBadEnterFrameDisconnectsTheSession(t *testing.T) {
	h := startGame(t, nil)
	gw := h.dial()
	gw.send(link.Frame{Kind: link.KindEnter, Session: 4, Payload: []byte{1}})
	gw.send(link.Frame{Kind: link.KindEnter, Session: 5, Payload: link.Enter{}.Marshal()}) // no player ID
	fs := gw.frames(200 * time.Millisecond)
	if !hasKind(fs, 4, link.KindDisconnect) || !hasKind(fs, 5, link.KindDisconnect) {
		t.Fatalf("frames: %+v", fs)
	}
}

// The server tells Redis how many rooms it hosts.
func TestRoomCountIsPublished(t *testing.T) {
	h := startGame(t, nil)
	lobby := h.dial()
	for i := 1; i <= 3; i++ {
		lobby.create(link.CreateRoom{RoomID: "r" + strconv.Itoa(i), Attendees: []string{"p" + strconv.Itoa(i)}})
	}
	h.waitFor("3 rooms", func() bool { return h.rooms() == 3 })
}
