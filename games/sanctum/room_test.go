package sanctum

import (
	"bufio"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
)

// These tests play sanctum on a real game server: a lobby server and the
// gateways are played by a test connection that speaks the link frames.

type testServer struct {
	t     *testing.T
	store *Memory
	reg   *registry.Memory
	conn  net.Conn

	mu      sync.Mutex
	clients map[uint64]*client
	closed  []string // rooms the host reported closed
}

func newTestServer(t *testing.T, cfg Config) *testServer {
	t.Helper()
	ts := &testServer{t: t, reg: registry.NewMemory(), clients: map[uint64]*client{}}
	if cfg.Store == nil {
		cfg.Store = NewMemory()
	}
	ts.store, _ = cfg.Store.(*Memory)
	srv := gamehost.NewServer(gamehost.Config{
		Game: New(cfg), ListenAddr: "127.0.0.1:0", TickRate: 100, MaxRoomPlayers: 8, Name: "g1",
		AdvertiseIP: "127.0.0.1", Registry: ts.reg,
		OnRoomClose: func(id string) { ts.mu.Lock(); ts.closed = append(ts.closed, id); ts.mu.Unlock() },
	})
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); srv.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for i := 0; i < 400; i++ {
		if _, ok := ts.reg.Server(registry.TypeGame, "g1"); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	c, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ts.conn = c
	go ts.readLoop(bufio.NewReader(c))
	return ts
}

func (ts *testServer) readLoop(br *bufio.Reader) {
	for {
		f, err := link.ReadFrame(br)
		if err != nil {
			return
		}
		ts.mu.Lock()
		c := ts.clients[f.Session]
		ts.mu.Unlock()
		if c != nil {
			select {
			case c.in <- f:
			default:
			}
		}
	}
}

func (ts *testServer) write(f link.Frame) {
	ts.t.Helper()
	if err := link.WriteFrame(ts.conn, f); err != nil {
		ts.t.Fatal(err)
	}
}

func (ts *testServer) createRoom(id, owner string, attendees ...string) byte {
	ts.t.Helper()
	// The create request is answered on session 1000, which no client uses.
	ts.mu.Lock()
	ch := &client{in: make(chan link.Frame, 8)}
	ts.clients[1000] = ch
	ts.mu.Unlock()
	ts.write(link.Frame{Kind: link.KindCreateRoom, Session: 1000, Payload: link.CreateRoom{
		RoomID: id, RoomName: "arena", Game: Name, Owner: owner, MaxPlayers: 6, Attendees: attendees,
	}.Marshal()})
	select {
	case f := <-ch.in:
		return f.Payload[0]
	case <-time.After(2 * time.Second):
		ts.t.Fatal("no answer to the create request")
	}
	return 255
}

func (ts *testServer) roomsOpen() int {
	i, _ := ts.reg.Server(registry.TypeGame, "g1")
	return i.Rooms
}

func (ts *testServer) waitRoomsClosed() {
	ts.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for ts.roomsOpen() != 0 {
		if time.Now().After(deadline) {
			ts.t.Fatal("the room did not close")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type client struct {
	ts     *testServer
	t      *testing.T
	player string
	sess   uint64
	in     chan link.Frame
}

// enter seats the player and waits until the game has sent the first room
// notification (their character is loaded).
func (ts *testServer) enter(session uint64, player string) *client {
	ts.t.Helper()
	c := &client{ts: ts, t: ts.t, player: player, sess: session, in: make(chan link.Frame, 256)}
	ts.mu.Lock()
	ts.clients[session] = c
	ts.mu.Unlock()
	ts.write(link.Frame{Kind: link.KindEnter, Session: session, Payload: link.Enter{PlayerID: player}.Marshal()})
	c.wait(pb.MsgEnterGameRes, nil)
	return c
}

func (c *client) send(id uint16, m pb.Message) {
	c.t.Helper()
	var payload []byte
	if m != nil {
		payload = pb.MustMarshal(m)
	}
	c.ts.write(link.Frame{Kind: link.KindData, Session: c.sess, MsgID: id, Payload: payload})
}

// wait returns the next message with this ID, throwing the ones before it away.
func (c *client) wait(id uint16, into pb.Message) {
	c.t.Helper()
	if !c.waitFor(id, into, 4*time.Second) {
		c.t.Fatalf("%s: no %s", c.player, pb.MsgName(id))
	}
}

func (c *client) waitFor(id uint16, into pb.Message, d time.Duration) bool {
	timeout := time.After(d)
	for {
		select {
		case f := <-c.in:
			if f.Kind == link.KindData && f.MsgID == id {
				if into != nil {
					if err := pb.Unmarshal(f.Payload, into); err != nil {
						c.t.Fatalf("%s: bad %s: %v", c.player, pb.MsgName(id), err)
					}
				}
				return true
			}
		case <-timeout:
			return false
		}
	}
}

// expectError waits for an ERROR_RES and returns it.
func (c *client) expectError() *pb.ErrorRes {
	c.t.Helper()
	var e pb.ErrorRes
	c.wait(pb.MsgErrorRes, &e)
	return &e
}

// seen reports whether a message with this ID arrives within d.
func (c *client) seen(id uint16, d time.Duration) bool { return c.waitFor(id, nil, d) }

// left reports whether the gateway was told to stop routing for the player.
func (c *client) leftToLobby(d time.Duration) bool {
	timeout := time.After(d)
	for {
		select {
		case f := <-c.in:
			if f.Kind == link.KindData && f.MsgID == pb.MsgMoveToLobbyNoti {
				return true
			}
		case <-timeout:
			return false
		}
	}
}

// character stores a character with the given values, so a test does not
// depend on the luck the game would roll.
func presetCharacter(t *testing.T, s *Memory, player string, health, luck int) {
	t.Helper()
	if _, err := s.LoadOrCreateCharacter(context.Background(), player, Character{Nickname: "n-" + player, Health: health, Luck: luck}); err != nil {
		t.Fatal(err)
	}
}

func fastConfig(s *Memory) Config {
	return Config{Store: s, WaitTime: 5 * time.Second, PlaceTime: 3 * time.Second, TurnTime: 3 * time.Second, GameTime: 30 * time.Second, Reward: 100, Seed: 11}
}

func boardOf(m *pb.SanctumMapNoti) *Board {
	d := MapData{Size: int(m.Size)}
	for _, c := range m.Mountains {
		d.Mountains = append(d.Mountains, cellOf(c))
	}
	for _, c := range m.Sanctums {
		d.Sanctums = append(d.Sanctums, cellOf(c))
	}
	for _, f := range m.Fences {
		d.Fences = append(d.Fences, Fence{X: int(f.X), Y: int(f.Y), South: f.South})
	}
	b, ok := BoardFromData(d)
	if !ok {
		panic("the map of the game is not a board")
	}
	return b
}

// duel is a started game of two characters that stand next to each other.
type duel struct {
	ts           *testServer
	alice, bob   *client
	board        *Board
	aPos, bPos   Cell
	mapNoti      pb.SanctumMapNoti
	firstTurnMsg pb.SanctumTurnNoti
}

// startDuel plays the beginning of a game: alice (the creator) and bob enter,
// alice starts the game and both choose neighbouring cells. It returns when
// alice's first turn has begun.
func startDuel(t *testing.T, ts *testServer, roomID string) *duel {
	t.Helper()
	if st := ts.createRoom(roomID, "alice", "alice", "bob"); st != link.CreateOK {
		t.Fatalf("create: %d", st)
	}
	d := &duel{ts: ts}
	d.alice = ts.enter(1, "alice")
	d.bob = ts.enter(2, "bob")
	var rn pb.SanctumRoomNoti
	d.bob.wait(pb.MsgSanctumRoomNoti, &rn)
	for len(rn.Characters) < 2 {
		d.bob.wait(pb.MsgSanctumRoomNoti, &rn)
	}
	d.alice.send(pb.MsgSanctumStartReq, nil)
	d.alice.wait(pb.MsgSanctumMapNoti, &d.mapNoti)
	d.bob.wait(pb.MsgSanctumMapNoti, nil)
	d.board = boardOf(&d.mapNoti)

	// Two cells that a Strike reaches from one to the other.
	for _, c := range d.board.FreeCells() {
		for _, dd := range eight {
			n := Cell{c.X + dd.X, c.Y + dd.Y}
			if d.board.Walkable(n) {
				d.aPos, d.bPos = c, n
				goto found
			}
		}
	}
	t.Fatal("no two neighbouring cells")
found:
	d.alice.send(pb.MsgSanctumPlaceReq, d.aPos.pb())
	var placed pb.Cell
	d.alice.wait(pb.MsgSanctumPlacedRes, &placed)
	if cellOf(&placed) != d.aPos {
		t.Fatalf("placed %v", &placed)
	}
	d.bob.send(pb.MsgSanctumPlaceReq, d.bPos.pb())
	d.bob.wait(pb.MsgSanctumPlacedRes, nil)
	d.alice.wait(pb.MsgSanctumTurnNoti, &d.firstTurnMsg)
	d.bob.wait(pb.MsgSanctumTurnNoti, nil)
	return d
}

func act(c *client, move Cell, skill Skill, target Cell) {
	c.send(pb.MsgSanctumActReq, &pb.SanctumActReq{Move: move.pb(), Skill: skill, Target: target.pb()})
}

// ---- the game from start to end ----

func TestAGameFromTheWaitingRoomToTheLobby(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	cfg := fastConfig(s)
	cfg.TurnTime, cfg.GameTime = 3*time.Second, 1500*time.Millisecond // bob does nothing, so the clock ends the game
	ts := newTestServer(t, cfg)
	d := startDuel(t, ts, "7")

	if d.firstTurnMsg.PlayerId != "alice" || d.firstTurnMsg.Turn != 1 {
		t.Fatalf("first turn: %+v", &d.firstTurnMsg)
	}
	if len(d.firstTurnMsg.Skills) != 3 {
		t.Fatalf("a character has three skills: %+v", &d.firstTurnMsg)
	}
	if d.mapNoti.MapId == 0 {
		t.Fatal("the map was not stored")
	}

	// Alice stays and strikes: bob is next to her. The noise of a critical hit
	// is ruled out by luck 0. Only alice is told where she is.
	act(d.alice, d.aPos, Strike, Cell{-1, -1})
	var forAlice, forBob pb.SanctumActNoti
	d.alice.wait(pb.MsgSanctumActNoti, &forAlice)
	d.bob.wait(pb.MsgSanctumActNoti, &forBob)
	if len(forBob.Hits) != 1 || forBob.Hits[0].PlayerId != "bob" || forBob.Hits[0].Damage != 10 || forBob.Hits[0].Health != 90 || forBob.Hits[0].Critical {
		t.Fatalf("the strike: %+v", &forBob)
	}
	if forAlice.Position == nil || cellOf(forAlice.Position) != d.aPos || forBob.Position != nil {
		t.Fatalf("positions: alice's copy %v, bob's copy %v", forAlice.Position, forBob.Position)
	}

	// Bob's turn: he smites alice's cell (30). Then alice has to wait for her
	// Strike to cool down: she may use another skill, not the same one.
	var turn pb.SanctumTurnNoti
	d.bob.wait(pb.MsgSanctumTurnNoti, &turn)
	if turn.PlayerId != "bob" || turn.Turn != 2 {
		t.Fatalf("second turn: %+v", &turn)
	}
	act(d.bob, d.bPos, Smite, d.aPos)
	d.alice.wait(pb.MsgSanctumActNoti, &forAlice)
	if len(forAlice.Hits) != 1 || forAlice.Hits[0].PlayerId != "alice" || forAlice.Hits[0].Damage != 30 || forAlice.Hits[0].Health != 70 {
		t.Fatalf("the smite: %+v", &forAlice)
	}
	d.alice.wait(pb.MsgSanctumTurnNoti, &turn)
	if turn.PlayerId != "alice" {
		t.Fatalf("third turn: %+v", &turn)
	}
	cd := map[Skill]int32{}
	for _, s := range turn.Skills {
		cd[s.Skill] = s.Cooldown
	}
	if cd[Strike] != 1 || cd[Diagonal] != 0 || cd[Smite] != 0 {
		t.Fatalf("cooldowns after one strike: %v", cd)
	}
	act(d.alice, d.aPos, Strike, Cell{-1, -1})
	if e := d.alice.expectError(); e.Code != pb.ErrBadMessage || e.RequestId != uint32(pb.MsgSanctumActReq) {
		t.Fatalf("a skill that is cooling down: %+v", e)
	}

	// Nobody acts any more: the turns run out and the clock ends the game.
	var end pb.SanctumEndNoti
	d.alice.wait(pb.MsgSanctumEndNoti, &end)
	if end.Reason != pb.SanctumEndReason_SANCTUM_END_TIME_UP || len(end.Results) != 2 {
		t.Fatalf("end: %+v", &end)
	}
	byID := map[string]*pb.SanctumResult{}
	for _, r := range end.Results {
		byID[r.PlayerId] = r
	}
	a, b := byID["alice"], byID["bob"]
	if a.Health != 70 || b.Health != 90 || !a.Alive || !b.Alive {
		t.Fatalf("healths: %+v %+v", a, b)
	}
	// Everybody that is alive is paid; the one with the most health wins.
	if a.Reward != 100 || b.Reward != 100 || a.Money != 100 || a.Winner || !b.Winner {
		t.Fatalf("rewards: %+v %+v", a, b)
	}

	// Everybody is sent to the lobby and the room is gone.
	if !d.alice.leftToLobby(2*time.Second) || !d.bob.leftToLobby(2*time.Second) {
		t.Fatal("not everybody was sent to the lobby")
	}
	ts.waitRoomsClosed()

	// The game and what happened in it are stored, the money is paid.
	deadline := time.Now().Add(2 * time.Second)
	for len(s.Games()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	games := s.Games()
	if len(games) != 1 {
		t.Fatalf("%d games stored", len(games))
	}
	g := games[0]
	if g.RoomID != "7" || g.MapID != uint64(d.mapNoti.MapId) || g.Reason != int(pb.SanctumEndReason_SANCTUM_END_TIME_UP) || len(g.Members) != 2 {
		t.Fatalf("game record: %+v", g)
	}
	if g.Members[0].PlayerID != "alice" || g.Members[0].TurnOrder != 1 || g.Members[0].FinalHealth != 70 || g.Members[1].PlayerID != "bob" || g.Members[1].Winner != true {
		t.Fatalf("members: %+v", g.Members)
	}
	if len(g.Actions) < 2 {
		t.Fatalf("actions: %+v", g.Actions)
	}
	first := g.Actions[0]
	if first.Seq != 1 || first.PlayerID != "alice" || first.Skill != Strike || first.From != d.aPos || first.To != d.aPos ||
		len(first.Hits) != 1 || first.Hits[0].PlayerID != "bob" || first.Hits[0].Damage != 10 {
		t.Fatalf("first action: %+v", first)
	}
	if second := g.Actions[1]; second.PlayerID != "bob" || second.Skill != Smite || second.Target != d.aPos {
		t.Fatalf("second action: %+v", second)
	}
	for _, a := range g.Actions[2:] { // the turns nobody played
		if !a.Skipped || a.Skill != 0 {
			t.Fatalf("a skipped turn: %+v", a)
		}
	}
	if c, _ := s.Character("alice"); c.Money != 100 {
		t.Fatalf("alice's money: %d", c.Money)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.closed) != 1 || ts.closed[0] != "7" {
		t.Fatalf("the host reported %v closed", ts.closed)
	}
}

func TestTheLastCharacterStandingWins(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 20, 0) // a smite (30) is enough
	ts := newTestServer(t, fastConfig(s))
	d := startDuel(t, ts, "8")

	act(d.alice, d.aPos, Smite, d.bPos)
	var noti pb.SanctumActNoti
	d.bob.wait(pb.MsgSanctumActNoti, &noti)
	if len(noti.Hits) != 1 || !noti.Hits[0].Dead || noti.Hits[0].Health != 0 {
		t.Fatalf("the smite: %+v", &noti)
	}
	var end pb.SanctumEndNoti
	d.bob.wait(pb.MsgSanctumEndNoti, &end)
	if end.Reason != pb.SanctumEndReason_SANCTUM_END_LAST_STANDING {
		t.Fatalf("end: %+v", &end)
	}
	for _, r := range end.Results {
		switch r.PlayerId {
		case "alice":
			if !r.Alive || !r.Winner || r.Reward != 100 || r.Money != 100 {
				t.Fatalf("alice: %+v", r)
			}
		case "bob":
			if r.Alive || r.Winner || r.Reward != 0 || r.Health != 0 {
				t.Fatalf("bob: %+v", r)
			}
		}
	}
	if !d.alice.leftToLobby(2*time.Second) || !d.bob.leftToLobby(2*time.Second) {
		t.Fatal("not everybody was sent to the lobby")
	}
	ts.waitRoomsClosed()
	if c, _ := s.Character("bob"); c.Money != 0 {
		t.Fatalf("bob was paid %d", c.Money)
	}
}

// ---- waiting and starting ----

func TestOnlyTheCreatorStartsAndTheWaitEndsByItself(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	cfg := fastConfig(s)
	cfg.WaitTime = 700 * time.Millisecond
	ts := newTestServer(t, cfg)
	if st := ts.createRoom("9", "alice", "alice", "bob"); st != link.CreateOK {
		t.Fatal(st)
	}
	alice, bob := ts.enter(1, "alice"), ts.enter(2, "bob")

	bob.send(pb.MsgSanctumStartReq, nil)
	if e := bob.expectError(); e.Code != pb.ErrNotRoomOwner {
		t.Fatalf("bob started the game: %+v", e)
	}
	// Nobody starts: the wait runs out and the game begins by itself.
	var rn pb.SanctumRoomNoti
	for rn.Phase != pb.SanctumPhase_SANCTUM_PLACING {
		alice.wait(pb.MsgSanctumRoomNoti, &rn)
	}
	if rn.Owner != "alice" || len(rn.Characters) != 2 || rn.Characters[0].PlayerId != "alice" {
		t.Fatalf("room: %+v", &rn)
	}
	for _, c := range rn.Characters {
		if c.PlayerId != "alice" && c.Luck != 0 {
			t.Fatalf("alice was told bob's luck: %+v", c)
		}
	}
	if e := bobStartAgain(bob); e.Code != pb.ErrGameStarted {
		t.Fatalf("a start after the start: %+v", e)
	}
}

func bobStartAgain(c *client) *pb.ErrorRes {
	c.send(pb.MsgSanctumStartReq, nil)
	return c.expectError()
}

func TestWithoutEnoughPlayersTheRoomEnds(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	cfg := fastConfig(s)
	cfg.WaitTime = 400 * time.Millisecond
	ts := newTestServer(t, cfg)
	if st := ts.createRoom("10", "alice", "alice", "bob"); st != link.CreateOK {
		t.Fatal(st)
	}
	alice := ts.enter(1, "alice")

	alice.send(pb.MsgSanctumStartReq, nil)
	if e := alice.expectError(); e.Code != pb.ErrBadMessage {
		t.Fatalf("a start with one player: %+v", e)
	}
	var end pb.SanctumEndNoti
	alice.wait(pb.MsgSanctumEndNoti, &end)
	if end.Reason != pb.SanctumEndReason_SANCTUM_END_NOT_ENOUGH_PLAYERS || len(end.Results) != 0 {
		t.Fatalf("end: %+v", &end)
	}
	if !alice.leftToLobby(2 * time.Second) {
		t.Fatal("alice was not sent to the lobby")
	}
	ts.waitRoomsClosed()
	if len(s.Games()) != 0 || s.Maps() != 0 {
		t.Fatal("a game that never began was stored")
	}
}

func TestOneRoomCannotTakeMoreThanSixPlayers(t *testing.T) {
	ts := newTestServer(t, fastConfig(NewMemory()))
	if st := ts.createRoom("11", "p1", "p1", "p2", "p3", "p4", "p5", "p6", "p7"); st != link.CreateBad {
		t.Fatalf("7 attendees: status %d", st)
	}
	if st := ts.createRoom("12", "p1", "p1", "p2", "p3", "p4", "p5", "p6"); st != link.CreateOK {
		t.Fatalf("6 attendees: status %d", st)
	}
}

func TestTheMapSizeFollowsThePlayers(t *testing.T) {
	s := NewMemory()
	cfg := fastConfig(s)
	cfg.WaitTime = 400 * time.Millisecond
	ts := newTestServer(t, cfg)
	names := []string{"a", "b", "c", "d"}
	if st := ts.createRoom("13", "a", names...); st != link.CreateOK {
		t.Fatal(st)
	}
	var cs []*client
	for i, n := range names {
		cs = append(cs, ts.enter(uint64(i+1), n))
	}
	var m pb.SanctumMapNoti
	cs[0].wait(pb.MsgSanctumMapNoti, &m)
	if m.Size != 7 || m.RemainingMs <= 0 {
		t.Fatalf("4 players: %+v", &m)
	}
}

// ---- placing ----

func TestStartCellsAreChecked(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	ts := newTestServer(t, fastConfig(s))
	ts.createRoom("14", "alice", "alice", "bob")
	alice, bob := ts.enter(1, "alice"), ts.enter(2, "bob")
	var rn pb.SanctumRoomNoti
	for len(rn.Characters) < 2 {
		bob.wait(pb.MsgSanctumRoomNoti, &rn)
	}

	alice.send(pb.MsgSanctumPlaceReq, Cell{0, 0}.pb())
	if e := alice.expectError(); e.Code != pb.ErrBadMessage { // not the time yet
		t.Fatalf("a start cell before the game: %+v", e)
	}
	alice.send(pb.MsgSanctumStartReq, nil)
	var m pb.SanctumMapNoti
	alice.wait(pb.MsgSanctumMapNoti, &m)
	board := boardOf(&m)

	for _, bad := range []Cell{{-1, 0}, {int(m.Size), 0}, {0, 99}} {
		alice.send(pb.MsgSanctumPlaceReq, bad.pb())
		if e := alice.expectError(); e.Code != pb.ErrBadMessage {
			t.Fatalf("cell %v: %+v", bad, e)
		}
	}
	if len(m.Mountains) > 0 {
		alice.send(pb.MsgSanctumPlaceReq, m.Mountains[0])
		if e := alice.expectError(); e.Code != pb.ErrBadMessage {
			t.Fatalf("a mountain: %+v", e)
		}
	}
	free := board.FreeCells()
	alice.send(pb.MsgSanctumPlaceReq, free[0].pb())
	alice.wait(pb.MsgSanctumPlacedRes, nil)
	bob.send(pb.MsgSanctumPlaceReq, free[0].pb())
	if e := bob.expectError(); e.Code != pb.ErrBadMessage {
		t.Fatalf("a cell that is taken: %+v", e)
	}
	// A character may change its mind until the time is up.
	alice.send(pb.MsgSanctumPlaceReq, free[1].pb())
	alice.wait(pb.MsgSanctumPlacedRes, nil)
	bob.send(pb.MsgSanctumPlaceReq, free[0].pb())
	bob.wait(pb.MsgSanctumPlacedRes, nil)
	var turn pb.SanctumTurnNoti
	alice.wait(pb.MsgSanctumTurnNoti, &turn) // both placed: the game begins at once
	if turn.PlayerId != "alice" {
		t.Fatalf("turn: %+v", &turn)
	}
}

func TestCharactersThatDidNotChooseAreSetOnFreeCells(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	cfg := fastConfig(s)
	cfg.PlaceTime = 400 * time.Millisecond
	ts := newTestServer(t, cfg)
	ts.createRoom("15", "alice", "alice", "bob")
	alice, bob := ts.enter(1, "alice"), ts.enter(2, "bob")
	alice.send(pb.MsgSanctumStartReq, nil)
	var pa, pbCell pb.Cell
	alice.wait(pb.MsgSanctumPlacedRes, &pa)
	bob.wait(pb.MsgSanctumPlacedRes, &pbCell)
	if cellOf(&pa) == cellOf(&pbCell) {
		t.Fatal("two characters on one cell")
	}
	if !alice.seen(pb.MsgSanctumTurnNoti, 2*time.Second) {
		t.Fatal("the game did not begin")
	}
}

// ---- turns ----

func TestWrongActionsAreRefusedAndTheTurnGoesOn(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	ts := newTestServer(t, fastConfig(s))
	d := startDuel(t, ts, "16")

	// Not bob's turn.
	act(d.bob, d.bPos, Strike, Cell{-1, -1})
	if e := d.bob.expectError(); e.Code != pb.ErrBadMessage {
		t.Fatalf("bob acted out of turn: %+v", e)
	}
	// A skill must be used.
	d.alice.send(pb.MsgSanctumActReq, &pb.SanctumActReq{Move: d.aPos.pb()})
	if e := d.alice.expectError(); e.Code != pb.ErrBadMessage {
		t.Fatalf("a turn without a skill: %+v", e)
	}
	// Moves that are not one step, onto a mountain, through a fence, onto
	// another character or off the board.
	bad := []Cell{{d.aPos.X + 2, d.aPos.Y}, {d.aPos.X + 1, d.aPos.Y + 1}, {-1, d.aPos.Y}, d.bPos}
	for _, n := range []Cell{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
		to := Cell{d.aPos.X + n.X, d.aPos.Y + n.Y}
		if !d.board.CanMove(d.aPos, to) {
			bad = append(bad, to)
		}
	}
	for _, to := range bad {
		if to == d.aPos {
			continue
		}
		act(d.alice, to, Strike, Cell{-1, -1})
		if e := d.alice.expectError(); e.Code != pb.ErrBadMessage {
			t.Fatalf("move to %v from %v: %+v", to, d.aPos, e)
		}
	}
	// A smite needs a cell on the board.
	act(d.alice, d.aPos, Smite, Cell{99, 99})
	if e := d.alice.expectError(); e.Code != pb.ErrBadMessage {
		t.Fatalf("a smite off the board: %+v", e)
	}
	// A legal action still works after all of that.
	act(d.alice, d.aPos, Diagonal, Cell{-1, -1})
	var noti pb.SanctumActNoti
	d.alice.wait(pb.MsgSanctumActNoti, &noti)
	if noti.PlayerId != "alice" || noti.Skill != Diagonal || noti.Skipped {
		t.Fatalf("act: %+v", &noti)
	}
}

func TestMovingChangesWhereTheSkillReaches(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	ts := newTestServer(t, fastConfig(s))
	d := startDuel(t, ts, "17")

	// Alice steps to a free neighbouring cell, away from bob if she can, and
	// strikes: bob is hit only if the new cell is still next to his.
	var step *Cell
	for _, n := range []Cell{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
		to := Cell{d.aPos.X + n.X, d.aPos.Y + n.Y}
		if to != d.bPos && d.board.CanMove(d.aPos, to) {
			step = &to
			break
		}
	}
	if step == nil {
		t.Skip("alice cannot step anywhere on this map")
	}
	near := abs(step.X-d.bPos.X) <= 1 && abs(step.Y-d.bPos.Y) <= 1
	act(d.alice, *step, Strike, Cell{-1, -1})
	var noti pb.SanctumActNoti
	d.alice.wait(pb.MsgSanctumActNoti, &noti)
	if cellOf(noti.Position) != *step {
		t.Fatalf("alice is told %v, she moved to %v", noti.Position, *step)
	}
	if hit := len(noti.Hits) == 1; hit != near {
		t.Fatalf("moved to %v, bob at %v: hits %v", *step, d.bPos, noti.Hits)
	}
}

func TestATurnThatRunsOutIsSkipped(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	cfg := fastConfig(s)
	cfg.TurnTime = 300 * time.Millisecond
	ts := newTestServer(t, cfg)
	d := startDuel(t, ts, "18")

	var noti pb.SanctumActNoti
	d.bob.wait(pb.MsgSanctumActNoti, &noti)
	if !noti.Skipped || noti.PlayerId != "alice" || noti.Skill != pb.SanctumSkill_SANCTUM_SKILL_NONE || len(noti.Hits) != 0 {
		t.Fatalf("skipped turn: %+v", &noti)
	}
	var turn pb.SanctumTurnNoti
	d.bob.wait(pb.MsgSanctumTurnNoti, &turn)
	if turn.PlayerId != "bob" || turn.Turn != 2 {
		t.Fatalf("next turn: %+v", &turn)
	}
}

func TestSanctumsLightUpWhenHitAndStayLit(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	ts := newTestServer(t, fastConfig(s))
	d := startDuel(t, ts, "19")

	if len(d.mapNoti.Sanctums) < 3 {
		t.Fatalf("sanctums: %v", d.mapNoti.Sanctums)
	}
	target := cellOf(d.mapNoti.Sanctums[0])
	if target == d.aPos {
		target = cellOf(d.mapNoti.Sanctums[1])
	}
	act(d.alice, d.aPos, Smite, target)
	var noti pb.SanctumActNoti
	d.bob.wait(pb.MsgSanctumActNoti, &noti)
	if len(noti.LitSanctums) != 1 || cellOf(noti.LitSanctums[0]) != target {
		t.Fatalf("lit after a smite on a sanctum: %v", noti.LitSanctums)
	}
	if noti.Position != nil {
		t.Fatal("bob was told where alice stands")
	}
	// Bob smites a cell that is no sanctum: the lit one is still reported.
	var turn pb.SanctumTurnNoti
	d.bob.wait(pb.MsgSanctumTurnNoti, &turn)
	plain := Cell{-1, -1}
	for _, c := range d.board.FreeCells() {
		if !d.board.IsSanctum(c) && c != d.bPos {
			plain = c
			break
		}
	}
	act(d.bob, d.bPos, Smite, plain)
	for noti.PlayerId != "bob" { // alice's channel still holds her own action
		d.alice.wait(pb.MsgSanctumActNoti, &noti)
	}
	if len(noti.LitSanctums) != 1 || cellOf(noti.LitSanctums[0]) != target {
		t.Fatalf("lit after another action: %+v", &noti)
	}
}

// ---- critical hits ----

func TestLuckDecidesCriticalHits(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 1000) // always critical
	presetCharacter(t, s, "bob", 100, 0)
	ts := newTestServer(t, fastConfig(s))
	d := startDuel(t, ts, "20")

	act(d.alice, d.aPos, Strike, Cell{-1, -1})
	var noti pb.SanctumActNoti
	d.bob.wait(pb.MsgSanctumActNoti, &noti)
	h := noti.Hits[0]
	if !h.Critical || (h.Multiplier != 1.5 && h.Multiplier != 2) || (h.Damage != 15 && h.Damage != 20) || h.Health != 100-h.Damage {
		t.Fatalf("critical hit: %+v", h)
	}
}

// ---- leaving ----

func TestDeadCharactersMayLeaveButLivingOnesMayNot(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	presetCharacter(t, s, "carol", 20, 0)
	ts := newTestServer(t, fastConfig(s))
	ts.createRoom("21", "alice", "alice", "bob", "carol")
	alice, bob, carol := ts.enter(1, "alice"), ts.enter(2, "bob"), ts.enter(3, "carol")
	var rn pb.SanctumRoomNoti
	for len(rn.Characters) < 3 {
		carol.wait(pb.MsgSanctumRoomNoti, &rn)
	}
	alice.send(pb.MsgSanctumStartReq, nil)
	var m pb.SanctumMapNoti
	alice.wait(pb.MsgSanctumMapNoti, &m)
	board := boardOf(&m)
	free := board.FreeCells()
	for i, c := range []*client{alice, bob, carol} {
		c.send(pb.MsgSanctumPlaceReq, free[i].pb())
		c.wait(pb.MsgSanctumPlacedRes, nil)
	}
	alice.wait(pb.MsgSanctumTurnNoti, nil)

	// Alice kills carol with a smite.
	act(alice, free[0], Smite, free[2])
	var noti pb.SanctumActNoti
	carol.wait(pb.MsgSanctumActNoti, &noti)
	if len(noti.Hits) != 1 || !noti.Hits[0].Dead {
		t.Fatalf("carol survived: %+v", &noti)
	}

	// The turn goes on to bob (carol's death does not stop the game).
	var turn pb.SanctumTurnNoti
	for turn.PlayerId != "bob" {
		bob.wait(pb.MsgSanctumTurnNoti, &turn)
	}

	// The living may not leave, the dead may.
	bob.send(pb.MsgSanctumLeaveReq, nil)
	if e := bob.expectError(); e.Code != pb.ErrGameStarted {
		t.Fatalf("bob left a game he is in: %+v", e)
	}
	carol.send(pb.MsgSanctumLeaveReq, nil)
	if !carol.leftToLobby(2 * time.Second) {
		t.Fatal("carol was not sent to the lobby")
	}
	// The game goes on for the other two.
	if ts.roomsOpen() != 1 {
		t.Fatal("the room closed with two characters in it")
	}
}

func TestWhoLeavesTheGameIsOutOfIt(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	ts := newTestServer(t, fastConfig(s))
	d := startDuel(t, ts, "22")

	// Bob's connection drops while it is alice's turn: she is the last one.
	ts.write(link.Frame{Kind: link.KindDisconnect, Session: 2})
	var end pb.SanctumEndNoti
	d.alice.wait(pb.MsgSanctumEndNoti, &end)
	if end.Reason != pb.SanctumEndReason_SANCTUM_END_LAST_STANDING {
		t.Fatalf("end: %+v", &end)
	}
	for _, r := range end.Results {
		if r.PlayerId == "alice" && (!r.Winner || r.Reward != 100) {
			t.Fatalf("alice: %+v", r)
		}
		if r.PlayerId == "bob" && (r.Alive || r.Reward != 0) {
			t.Fatalf("bob: %+v", r)
		}
	}
	ts.waitRoomsClosed()
}

func TestAGameWhoseCharactersAllLeaveIsStoredOnceAndThePayoutGoesToTheLastOne(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	ts := newTestServer(t, fastConfig(s))
	startDuel(t, ts, "23")
	ts.write(link.Frame{Kind: link.KindDisconnect, Session: 1})
	ts.write(link.Frame{Kind: link.KindDisconnect, Session: 2})
	ts.waitRoomsClosed()
	deadline := time.Now().Add(2 * time.Second)
	for len(s.Games()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	games := s.Games()
	if len(games) != 1 {
		t.Fatalf("games: %d", len(games))
	}
	// Alice went first, so bob was the last one standing when the game ended;
	// that he went too afterwards changes nothing.
	paid := 0
	for _, m := range games[0].Members {
		if m.Reward != 0 {
			paid++
			if m.PlayerID != "bob" {
				t.Fatalf("the payout went to %s", m.PlayerID)
			}
		}
	}
	if paid != 1 {
		t.Fatalf("%d characters paid: %+v", paid, games[0].Members)
	}
}

// ---- storage ----

func TestTheSameMapIsStoredOnce(t *testing.T) {
	s := NewMemory()
	for _, p := range []string{"alice", "bob"} {
		presetCharacter(t, s, p, 100, 0)
	}
	cfg := fastConfig(s) // the same Seed: both rooms make the same map
	ts := newTestServer(t, cfg)
	d1 := startDuel(t, ts, "30")
	ts.write(link.Frame{Kind: link.KindDisconnect, Session: 1})
	ts.write(link.Frame{Kind: link.KindDisconnect, Session: 2})
	ts.waitRoomsClosed()
	_ = d1
	ts.mu.Lock()
	delete(ts.clients, 1)
	delete(ts.clients, 2)
	ts.mu.Unlock()

	d2 := startDuel(t, ts, "31")
	if d2.mapNoti.MapId != d1.mapNoti.MapId || d1.mapNoti.MapId == 0 {
		t.Fatalf("map IDs %d and %d", d1.mapNoti.MapId, d2.mapNoti.MapId)
	}
	if s.Maps() != 1 {
		t.Fatalf("%d maps stored", s.Maps())
	}
	data, ok := s.MapOf(uint64(d1.mapNoti.MapId))
	if b, _ := BoardFromData(data); !ok || b.Hash() != boardOf(&d1.mapNoti).Hash() {
		t.Fatal("the stored map is not the map that was played")
	}
}

func TestGameGoesOnWhenTheMapCannotBeStored(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	s.FailMaps = true
	ts := newTestServer(t, fastConfig(s))
	d := startDuel(t, ts, "32")
	if d.mapNoti.MapId != 0 {
		t.Fatalf("map ID %d without a stored map", d.mapNoti.MapId)
	}
}

func TestAPlayerWhoseCharacterCannotBeLoadedIsSentBack(t *testing.T) {
	s := NewMemory()
	s.FailCharacters = true
	ts := newTestServer(t, fastConfig(s))
	ts.createRoom("33", "alice", "alice", "bob")
	c := &client{ts: ts, t: t, player: "alice", sess: 1, in: make(chan link.Frame, 64)}
	ts.mu.Lock()
	ts.clients[1] = c
	ts.mu.Unlock()
	ts.write(link.Frame{Kind: link.KindEnter, Session: 1, Payload: link.Enter{PlayerID: "alice"}.Marshal()})
	if e := c.expectError(); e.Code != pb.ErrInternal {
		t.Fatalf("error: %+v", e)
	}
	if !c.leftToLobby(2 * time.Second) {
		t.Fatal("alice was not sent to the lobby")
	}
}

func TestNewCharactersGetTheirStartValuesAndKeepThem(t *testing.T) {
	s := NewMemory()
	cfg := fastConfig(s)
	cfg.LuckMin, cfg.LuckMax, cfg.MaxHealth = 100, 200, 80
	ts := newTestServer(t, cfg)
	ts.createRoom("34", "zed", "zed", "yan")
	ts.enter(1, "zed")
	ts.enter(2, "yan")
	z, ok := s.Character("zed")
	if !ok || z.Luck < 100 || z.Luck > 200 || z.Health != 80 || z.Nickname == "" || z.Money != 0 || z.ID == 0 {
		t.Fatalf("new character: %+v", z)
	}
}

func TestALateAttendeeIsSentBack(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	cfg := fastConfig(s)
	ts := newTestServer(t, cfg)
	ts.createRoom("35", "alice", "alice", "bob", "carol")
	alice, bob := ts.enter(1, "alice"), ts.enter(2, "bob")
	var rn pb.SanctumRoomNoti
	for len(rn.Characters) < 2 {
		bob.wait(pb.MsgSanctumRoomNoti, &rn)
	}
	alice.send(pb.MsgSanctumStartReq, nil)
	alice.wait(pb.MsgSanctumMapNoti, nil)

	carol := &client{ts: ts, t: t, player: "carol", sess: 3, in: make(chan link.Frame, 64)}
	ts.mu.Lock()
	ts.clients[3] = carol
	ts.mu.Unlock()
	ts.write(link.Frame{Kind: link.KindEnter, Session: 3, Payload: link.Enter{PlayerID: "carol"}.Marshal()})
	if !carol.leftToLobby(2 * time.Second) {
		t.Fatal("a late attendee stayed in the game")
	}
}

// Reward 0 means no reward; it is not replaced by a default.
func TestZeroRewardIsKept(t *testing.T) {
	g := New(Config{Reward: 0}).(*game)
	if g.cfg.Reward != 0 {
		t.Fatalf("reward = %d", g.cfg.Reward)
	}
}

// A negative reward is refused: the database keeps money unsigned.
func TestNegativeRewardIsRefused(t *testing.T) {
	if err := (Config{Reward: -1}).Validate(); err == nil {
		t.Fatal("a negative reward was accepted")
	}
	for _, r := range []int64{0, 100} {
		if err := (Config{Reward: r}).Validate(); err != nil {
			t.Fatalf("reward %d: %v", r, err)
		}
	}
}
