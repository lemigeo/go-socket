// Package e2e runs a real gateway, lobby server and game server in-process and
// drives them with raw TCP clients speaking length-prefixed protobuf packets. After login
// every packet is encrypted, and the test client does what a real client does:
// it sends its public key in LoginReq, derives the keys from LoginRes and
// seals everything it sends from then on.
package e2e

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/games/sandbox"
	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/lobby"
	"github.com/lemigeo/go-socket/internal/packet"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/redis"
	"github.com/lemigeo/go-socket/internal/redis/redistest"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/secure"
	"github.com/lemigeo/go-socket/internal/store"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type stack struct {
	t         *testing.T
	ctx       context.Context
	gwAddr    string
	gwWSAddr  string             // the last gateway's WebSocket address
	stopGame  context.CancelFunc // stops only the first game server
	stopLobby context.CancelFunc // stops only the first lobby server
	rooms     *store.Memory      // what the lobbies persisted (stands in for MySQL)
	reg       *registry.Memory   // Redis: user locations, game servers, room members
	capacity  int                // players per room on the lobby servers
	lobbyGame string             // the Game of lobby servers added later with addLobby

	// The integration tests (integration_test.go) run on real stores instead.
	regIface   registry.Registry
	roomsIface store.Rooms
}

// registry returns the Redis stand-in or, in an integration test, the real one.
func (s *stack) registry() registry.Registry {
	if s.regIface != nil {
		return s.regIface
	}
	return s.reg
}

// roomStore returns the room table stand-in or the real one.
func (s *stack) roomStore() store.Rooms {
	if s.roomsIface != nil {
		return s.roomsIface
	}
	return s.rooms
}

// startStack starts a gateway, a lobby server ("lobby-1", rooms of two) and a
// game server ("game-1"), all sharing one in-memory registry.
func startStack(t *testing.T, gwCfg gateway.Config) *stack {
	return startStackWith(t, gwCfg, nil)
}

// startStackWith is startStack with a chance to change the game server's config.
func startStackWith(t *testing.T, gwCfg gateway.Config, gameCfg func(*gamehost.Config)) *stack {
	return startStackSized(t, gwCfg, gameCfg, 2)
}

// startStackSized is startStackWith with the room capacity of the lobby servers.
func startStackSized(t *testing.T, gwCfg gateway.Config, gameCfg func(*gamehost.Config), capacity int) *stack {
	return startStackFull(t, gwCfg, gameCfg, capacity, 0, 0, nil)
}

// startStackFull is startStackSized with the lobby's waiting time for rooms and
// the delay of its retries (see lobby.Config), and a way to wrap the room
// table (the wrapper gets the stand-in or the real one).
func startStackFull(t *testing.T, gwCfg gateway.Config, gameCfg func(*gamehost.Config), capacity int, roomWait, roomRetry time.Duration, wrap func(store.Rooms) store.Rooms) *stack {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s := &stack{t: t, ctx: ctx, reg: registry.NewMemory(), rooms: store.NewMemory(), capacity: capacity}
	s.stopGame = s.addGameServer("game-1", gameCfg)

	rooms := s.roomStore()
	if wrap != nil {
		rooms = wrap(rooms)
	}
	ls := lobby.NewServer(lobby.Config{
		ListenAddr: "127.0.0.1:0", MaxRoomPlayers: capacity, Rooms: rooms, Name: "lobby-1", Registry: s.registry(),
		NoticeInterval: 10 * time.Millisecond, Logger: quiet, RoomWait: roomWait, RoomRetry: roomRetry,
	})
	if err := ls.Listen(); err != nil {
		t.Fatal(err)
	}
	lobbyCtx, stopLobby := context.WithCancel(ctx)
	s.stopLobby = stopLobby
	go ls.Serve(lobbyCtx)

	s.gwAddr = s.startGateway(ls.Addr().String(), gwCfg)
	return s
}

// addGameServer starts another game server in the shared registry and returns
// the function that stops it. The gateways find it through the registry.
func (s *stack) addGameServer(name string, mutate func(*gamehost.Config)) context.CancelFunc {
	s.t.Helper()
	cfg := gamehost.Config{
		Game: sandbox.New(), ListenAddr: "127.0.0.1:0", TickRate: 50, Name: name, AdvertiseIP: "127.0.0.1", Registry: s.registry(), Logger: quiet,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	gs := gamehost.NewServer(cfg)
	if err := gs.Listen(); err != nil {
		s.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(s.ctx)
	go gs.Serve(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if list, err := s.registry().ListServers(context.Background(), registry.TypeGame); err == nil {
			for _, info := range list {
				if info.Name == name {
					return stop
				}
			}
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("game server %s never registered", name)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// addLobby starts a second lobby server (and a gateway in front of it) that
// shares the rooms and the registry, and returns the gateway's address.
func (s *stack) addLobby(name string) string {
	s.t.Helper()
	ls := lobby.NewServer(lobby.Config{
		ListenAddr: "127.0.0.1:0", MaxRoomPlayers: s.capacity, Game: s.lobbyGame, Rooms: s.roomStore(), Name: name, Registry: s.registry(),
		NoticeInterval: 10 * time.Millisecond, Logger: quiet,
	})
	if err := ls.Listen(); err != nil {
		s.t.Fatal(err)
	}
	go ls.Serve(s.ctx)
	return s.startGateway(ls.Addr().String(), gateway.Config{})
}

func (s *stack) startGateway(lobbyAddr string, cfg gateway.Config) string {
	s.t.Helper()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.WSAddr = "127.0.0.1:0"
	cfg.LobbyAddr = lobbyAddr
	cfg.Registry = s.registry()
	cfg.Logger = quiet
	if cfg.Auth == nil {
		cfg.Auth = gateway.DevAuth{}
	}
	gw := gateway.New(cfg)
	if err := gw.Listen(); err != nil {
		s.t.Fatal(err)
	}
	if err := gw.ListenWS(); err != nil {
		s.t.Fatal(err)
	}
	s.gwWSAddr = gw.WSAddr().String()
	go gw.Serve(s.ctx)
	deadline := time.Now().Add(3 * time.Second)
	for !gw.BackendUp() {
		if time.Now().After(deadline) {
			s.t.Fatal("gateway never connected to the lobby server")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return gw.Addr().String()
}

type inMsg struct {
	id      uint16
	payload []byte
}

type testClient struct {
	t    *testing.T
	conn net.Conn
	msgs chan inMsg
	err  chan error // receives the read loop's terminal error

	mu     sync.Mutex
	hs     *secure.Handshake
	sealer *secure.Cipher // set by the read loop when LOGIN_RES arrives
}

// dial opens a connection without logging in.
func (s *stack) dial(t *testing.T) *testClient { return dialAddr(t, s.gwAddr) }

func dialAddr(t *testing.T, addr string) *testClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return newTestClient(t, conn)
}

func newTestClient(t *testing.T, conn net.Conn) *testClient {
	t.Helper()
	c := &testClient{t: t, conn: conn, msgs: make(chan inMsg, 1024), err: make(chan error, 1)}
	t.Cleanup(func() { conn.Close() })
	go c.readLoop()
	return c
}

// readLoop reads plaintext packets until LOGIN_RES completes the key
// exchange, and encrypted ones afterwards.
func (c *testClient) readLoop() {
	defer close(c.msgs)
	var recv *secure.Cipher
	for {
		var (
			id      uint16
			payload []byte
			err     error
		)
		if recv == nil {
			id, payload, err = packet.Read(c.conn, 1<<20)
		} else {
			id, payload, err = packet.ReadSealed(c.conn, recv, 1<<20)
		}
		if err != nil {
			c.err <- err
			return
		}
		if recv == nil && id == pb.MsgLoginRes {
			var res pb.LoginRes
			c.mu.Lock()
			hs := c.hs
			c.mu.Unlock()
			if hs == nil || pb.Unmarshal(payload, &res) != nil {
				c.err <- io.ErrUnexpectedEOF
				return
			}
			send, r, err := hs.Finish(res.ServerPub)
			if err != nil {
				c.err <- err
				return
			}
			c.mu.Lock()
			c.sealer = send
			c.mu.Unlock()
			recv = r
		}
		c.msgs <- inMsg{id, payload}
	}
}

// connect dials and logs in with the dev token (the player ID).
func (s *stack) connect(t *testing.T, player string) *testClient {
	t.Helper()
	c := s.dial(t)
	if w := c.login(player); w.PlayerId != player {
		t.Fatalf("welcome for %q, want %q", w.PlayerId, player)
	}
	return c
}

// beginLogin starts a handshake and returns the plaintext LOGIN_REQ packet.
func (c *testClient) beginLogin(token string) []byte {
	c.t.Helper()
	hs, err := secure.NewHandshake()
	if err != nil {
		c.t.Fatal(err)
	}
	c.mu.Lock()
	c.hs = hs
	c.mu.Unlock()
	return mustPacket(pb.MsgLoginReq, pb.MustMarshal(&pb.LoginReq{Token: token, ClientPub: hs.PublicKey()}))
}

// login runs the whole login: LOGIN_REQ, LOGIN_RES, then the encrypted WELCOME_RES.
func (c *testClient) login(token string) *pb.WelcomeRes {
	c.t.Helper()
	if _, err := c.conn.Write(c.beginLogin(token)); err != nil {
		c.t.Fatal(err)
	}
	c.expect(pb.MsgLoginRes)
	return recv[pb.WelcomeRes](c, pb.MsgWelcomeRes)
}

// sealed returns the wire bytes of an encrypted packet. Sealing consumes a
// nonce, so the bytes must be sent in the order they were produced.
func (c *testClient) sealed(items ...inMsg) []byte {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealer == nil {
		c.t.Fatal("no session key yet")
	}
	var buf bytes.Buffer
	for _, m := range items {
		if err := packet.WriteSealed(&buf, c.sealer, m.id, m.payload); err != nil {
			c.t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func (c *testClient) write(b []byte) {
	c.t.Helper()
	if _, err := c.conn.Write(b); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

// sendRaw sends an encrypted packet with the given raw payload.
func (c *testClient) sendRaw(id uint16, payload []byte) {
	c.t.Helper()
	c.mu.Lock() // keep sealing and writing in one order
	defer c.mu.Unlock()
	if c.sealer == nil {
		c.t.Fatal("no session key yet")
	}
	if err := packet.WriteSealed(c.conn, c.sealer, id, payload); err != nil {
		c.t.Fatalf("send %s: %v", pb.MsgName(id), err)
	}
}

func (c *testClient) send(id uint16, m pb.Message) {
	c.t.Helper()
	var payload []byte
	if m != nil {
		payload = pb.MustMarshal(m)
	}
	c.sendRaw(id, payload)
}

// expect waits for the next message with the given ID, skipping others (such
// as the steady stream of state updates).
func (c *testClient) expect(id uint16) []byte {
	c.t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case m, ok := <-c.msgs:
			if !ok {
				c.t.Fatalf("connection closed while waiting for %s: %v", pb.MsgName(id), <-c.err)
			}
			if m.id == id {
				return m.payload
			}
		case <-timeout:
			c.t.Fatalf("timed out waiting for %s", pb.MsgName(id))
		}
	}
}

// recv waits for a message with the given ID and decodes it.
func recv[T any, PT interface {
	*T
	pb.Message
}](c *testClient, id uint16) *T {
	c.t.Helper()
	v := new(T)
	if err := pb.Unmarshal(c.expect(id), PT(v)); err != nil {
		c.t.Fatalf("decode %s: %v", pb.MsgName(id), err)
	}
	return v
}

// expectError waits for an ErrorRes with the given code and returns it.
func (c *testClient) expectError(code pb.ErrorCode) *pb.ErrorRes {
	c.t.Helper()
	res := recv[pb.ErrorRes](c, pb.MsgErrorRes)
	if res.Code != code {
		c.t.Fatalf("got error %s (%q), want %s", res.Code, res.Message, code)
	}
	return res
}

// waitEOF waits for the server to end the connection cleanly (FIN, not RST).
func (c *testClient) waitEOF() {
	c.t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-c.msgs:
			if ok {
				continue
			}
			if err := <-c.err; err != io.EOF {
				c.t.Fatalf("connection ended with %v, want a clean EOF", err)
			}
			return
		case <-timeout:
			c.t.Fatal("connection was not closed")
		}
	}
}

func mustPacket(id uint16, payload []byte) []byte {
	var b bytes.Buffer
	if err := packet.Write(&b, id, payload); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// enterGame sends ENTER_GAME_REQ and returns the ENTER_GAME_RES.
func (c *testClient) enterGame() *pb.JoinedRes {
	c.t.Helper()
	c.send(pb.MsgEnterGameReq, nil)
	return recv[pb.JoinedRes](c, pb.MsgEnterGameRes)
}

// expectNone fails if a message with the given ID arrives within d.
func (c *testClient) expectNone(id uint16, d time.Duration) {
	c.t.Helper()
	timeout := time.After(d)
	for {
		select {
		case m, ok := <-c.msgs:
			if !ok {
				return
			}
			if m.id == id {
				c.t.Fatalf("unexpected %s", pb.MsgName(id))
			}
		case <-timeout:
			return
		}
	}
}

// createRoom makes c create a room and returns its ID.
func (c *testClient) createRoom(name string) string {
	c.t.Helper()
	c.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: name})
	return recv[pb.JoinedRes](c, pb.MsgJoinedRes).Room.Id
}

// joinRoom makes c join a room.
func (c *testClient) joinRoom(id string) {
	c.t.Helper()
	c.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: id})
	c.expect(pb.MsgJoinedRes)
}

// playGame has owner create a room, the others join it, the owner start the
// game and everybody enter it. It returns the room ID.
func playGame(owner *testClient, others ...*testClient) string {
	owner.t.Helper()
	id := owner.createRoom("arena")
	for _, o := range others {
		o.joinRoom(id)
	}
	owner.send(pb.MsgStartGameReq, nil)
	for _, c := range append([]*testClient{owner}, others...) {
		c.expect(pb.MsgMoveToRoomNoti)
		c.enterGame()
	}
	return id
}

func findPlayer(players []*pb.PlayerState, id string) (*pb.PlayerState, bool) {
	for _, p := range players {
		if p.Id == id {
			return p, true
		}
	}
	return nil, false
}

func TestRoomLifecycle(t *testing.T) {
	s := startStack(t, gateway.Config{})

	// A room is a waiting room until its creator starts the game.
	alice := s.connect(t, "alice")
	alice.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: "arena", MaxPlayers: 2})
	joined := recv[pb.JoinedRes](alice, pb.MsgJoinedRes)
	if joined.Room == nil || joined.Room.Name != "arena" || joined.Room.MaxPlayers != 2 || joined.Room.Players != 1 {
		t.Fatalf("unexpected joined: %+v", joined)
	}
	roomID := joined.Room.Id

	bob := s.connect(t, "bob")
	bob.send(pb.MsgListRoomsReq, nil)
	list := recv[pb.ListRoomsRes](bob, pb.MsgListRoomsRes)
	if len(list.Rooms) != 1 || list.Rooms[0].Id != roomID || list.Rooms[0].Players != 1 {
		t.Fatalf("unexpected room list: %+v", list)
	}

	bob.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: roomID})
	if bobJoined := recv[pb.JoinedRes](bob, pb.MsgJoinedRes); bobJoined.Room.Players != 2 {
		t.Fatalf("bob should see 2 players, got %d", bobJoined.Room.Players)
	}

	// The room is full now.
	carol := s.connect(t, "carol")
	carol.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: roomID})
	if res := carol.expectError(pb.ErrRoomFull); res.RequestId != uint32(pb.MsgJoinRoomReq) {
		t.Fatalf("request_id = %d, want %d", res.RequestId, pb.MsgJoinRoomReq)
	}
	carol.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: "nope"})
	carol.expectError(pb.ErrRoomNotFound)
	carol.send(pb.MsgMoveReq, &pb.MoveReq{Dx: 1})
	carol.expectError(pb.ErrNotInRoom)

	// Nobody moves before the game starts.
	bob.send(pb.MsgMoveReq, &pb.MoveReq{Dx: 1})
	bob.expectError(pb.ErrNotInRoom)

	alice.send(pb.MsgStartGameReq, nil)
	for _, c := range []*testClient{alice, bob} {
		if m := recv[pb.RoomInfo](c, pb.MsgMoveToRoomNoti); m.Id != roomID || m.Name != "arena" || m.Players != 2 || m.MaxPlayers != 2 {
			t.Fatalf("unexpected move notice: %+v", m)
		}
	}
	if res := alice.enterGame(); len(res.Players) != 1 || res.You != "alice" || res.Room.Id != roomID {
		t.Fatalf("alice entered: %+v", res)
	}
	bobIn := bob.enterGame()
	if len(bobIn.Players) != 2 {
		t.Fatalf("bob should see 2 players, got %d", len(bobIn.Players))
	}
	if ev := recv[pb.PlayerEvent](alice, pb.MsgPlayerJoinedNoti); ev.PlayerId != "bob" {
		t.Fatalf("alice was told %q joined", ev.PlayerId)
	}

	// Movement is simulated by the server and broadcast to the room.
	start, _ := findPlayer(bobIn.Players, "bob")
	dx := float32(1)
	if start.X > 50 {
		dx = -1
	}
	bob.send(pb.MsgMoveReq, &pb.MoveReq{Dx: dx})
	moved := false
	for i := 0; i < 200 && !moved; i++ {
		st := recv[pb.StateNoti](alice, pb.MsgStateNoti)
		if p, ok := findPlayer(st.Players, "bob"); ok && (p.X-start.X)*dx > 0.5 {
			moved = true
		}
	}
	if !moved {
		t.Fatal("alice never saw bob move")
	}

	// Chat reaches everyone in the room, sender included.
	alice.send(pb.MsgChatReq, &pb.ChatReq{Text: "  hello  "})
	for _, c := range []*testClient{alice, bob} {
		if m := recv[pb.ChatNoti](c, pb.MsgChatNoti); m.From != "alice" || m.Text != "hello" {
			t.Fatalf("unexpected chat: %+v", m)
		}
	}

	// Leaving frees the slot and tells the others.
	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	if ev := recv[pb.PlayerEvent](alice, pb.MsgPlayerLeftNoti); ev.PlayerId != "bob" {
		t.Fatalf("alice was told %q left", ev.PlayerId)
	}

	// A room that has been played in is gone from the list once empty.
	alice.send(pb.MsgLeaveRoomReq, nil)
	alice.expect(pb.MsgLeftRes)
	alice.send(pb.MsgListRoomsReq, nil)
	if list := recv[pb.ListRoomsRes](alice, pb.MsgListRoomsRes); len(list.Rooms) != 0 {
		t.Fatalf("empty room was not removed: %+v", list)
	}
}

func TestDuplicateLoginKicksOldConnection(t *testing.T) {
	s := startStack(t, gateway.Config{})

	first := s.connect(t, "alice")
	first.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{})
	first.expect(pb.MsgJoinedRes)

	second := s.connect(t, "alice")

	first.expectError(pb.ErrDuplicateLogin)
	first.waitEOF()

	// The old session's room membership was released, so the room is gone.
	second.send(pb.MsgListRoomsReq, nil)
	if list := recv[pb.ListRoomsRes](second, pb.MsgListRoomsRes); len(list.Rooms) != 0 {
		t.Fatalf("room of the kicked session survived: %+v", list)
	}
}

// Messages are routed by ID: each of these is rejected by a different layer,
// and none of them may end the connection.
func TestRoutingErrorsKeepConnectionOpen(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.connect(t, "alice")

	// Unknown to the gateway (below 1000, no handler).
	c.send(5, nil)
	if res := c.expectError(pb.ErrUnknownMessage); res.RequestId != 5 {
		t.Fatalf("request_id = %d, want 5", res.RequestId)
	}
	// Server-to-client IDs are not requests: the gateway and the lobby both refuse them.
	c.send(pb.MsgHeartbeatRes, &pb.HeartbeatRes{})
	c.expectError(pb.ErrUnknownMessage)
	c.send(pb.MsgLoginRes, &pb.LoginRes{})
	c.expectError(pb.ErrUnknownMessage)
	c.send(pb.MsgErrorRes, &pb.ErrorRes{})
	c.expectError(pb.ErrUnknownMessage)
	c.send(pb.MsgWelcomeRes, &pb.WelcomeRes{PlayerId: "mallory"})
	c.expectError(pb.ErrUnknownMessage)
	c.send(4242, nil) // forwarded to the game server, which has no handler either
	c.expectError(pb.ErrUnknownMessage)

	// Payloads that do not decode.
	c.sendRaw(pb.MsgJoinRoomReq, []byte{0xff, 0xff})
	c.expectError(pb.ErrBadMessage)
	c.sendRaw(pb.MsgHeartbeatReq, []byte{0x08}) // truncated varint
	c.expectError(pb.ErrBadMessage)

	// Room traffic outside a room.
	c.send(pb.MsgLeaveRoomReq, nil)
	c.expectError(pb.ErrNotInRoom)
	c.send(pb.MsgChatReq, &pb.ChatReq{Text: "anyone?"})
	c.expectError(pb.ErrNotInRoom)

	// Inside the game the room's own router answers.
	playGame(c)
	c.send(1150, nil) // in the room range, but nothing handles it
	c.expectError(pb.ErrUnknownMessage)
	c.sendRaw(pb.MsgMoveReq, []byte{0xff})
	c.expectError(pb.ErrBadMessage)
	c.send(pb.MsgMoveReq, &pb.MoveReq{Dx: float32(math.NaN())}) // NANINF-BEGIN
	c.expectError(pb.ErrBadMessage)
	c.send(pb.MsgMoveReq, &pb.MoveReq{Dx: float32(math.Inf(1))})
	c.expectError(pb.ErrBadMessage) // NANINF-END

	// The connection survived all of that.
	c.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: 1})
	c.expect(pb.MsgHeartbeatRes)
}

func TestHeartbeat(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.connect(t, "alice")
	before := time.Now().UnixMilli()
	c.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: 123456})
	res := recv[pb.HeartbeatRes](c, pb.MsgHeartbeatRes)
	if res.ClientTimeMs != 123456 {
		t.Fatalf("client time not echoed: %+v", res)
	}
	if res.ServerTimeMs < before || res.ServerTimeMs > time.Now().UnixMilli() {
		t.Fatalf("implausible server time %d", res.ServerTimeMs)
	}
}

func TestAuthentication(t *testing.T) {
	auth := gateway.HMACAuth{Secret: []byte("test-secret")}
	s := startStack(t, gateway.Config{Auth: auth})

	for name, token := range map[string]string{
		"empty":  "",
		"forged": "forged.9999999999.00",
		"expired": gateway.HMACAuth{Secret: auth.Secret, Now: func() time.Time { return time.Now().Add(-time.Hour) }}.
			Issue("alice", time.Minute),
	} {
		c := s.dial(t)
		c.write(c.beginLogin(token))
		if res := c.expectError(pb.ErrUnauthorized); res.RequestId != uint32(pb.MsgLoginReq) {
			t.Fatalf("%s: request_id = %d", name, res.RequestId)
		}
		c.waitEOF()
	}

	// Anything but a login is refused before login.
	c := s.dial(t)
	c.write(mustPacket(pb.MsgListRoomsReq, nil))
	c.expectError(pb.ErrNotLoggedIn)
	c.waitEOF()

	// A valid token works, and logging in twice is an error.
	c = s.dial(t)
	if w := c.login(auth.Issue("alice", time.Minute)); w.PlayerId != "alice" {
		t.Fatalf("welcome for %q", w.PlayerId)
	}
	c.send(pb.MsgLoginReq, &pb.LoginReq{Token: auth.Issue("alice", time.Minute)})
	c.expectError(pb.ErrAlreadyLoggedIn)
	c.waitEOF()
}

func TestLoginTimeout(t *testing.T) {
	s := startStack(t, gateway.Config{LoginTimeout: 150 * time.Millisecond})
	c := s.dial(t) // says nothing
	c.expectError(pb.ErrNotLoggedIn)
	c.waitEOF()
}

func TestIdleTimeoutAndHeartbeatKeepAlive(t *testing.T) {
	s := startStack(t, gateway.Config{IdleTimeout: 300 * time.Millisecond})

	quietOne := s.connect(t, "quiet")
	chatty := s.connect(t, "chatty")

	// Heartbeats keep a connection alive for several idle periods.
	for i := 0; i < 8; i++ {
		chatty.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: int64(i)})
		chatty.expect(pb.MsgHeartbeatRes)
		time.Sleep(100 * time.Millisecond)
	}
	// The silent one was dropped long ago.
	quietOne.expectError(pb.ErrUnspecified)
	quietOne.waitEOF()
}

func TestOversizedPacketIsRejected(t *testing.T) {
	s := startStack(t, gateway.Config{MaxMessageSize: 64})
	c := s.connect(t, "alice")
	c.sendRaw(pb.MsgChatReq, make([]byte, 500))
	c.expectError(pb.ErrBadMessage)
	c.waitEOF()
}

func TestRateLimitClosesAbusiveClient(t *testing.T) {
	s := startStack(t, gateway.Config{RateLimit: 1, RateBurst: 5})
	c := s.connect(t, "alice")
	burst := make([]inMsg, 50)
	for i := range burst {
		burst[i] = inMsg{id: pb.MsgHeartbeatReq}
	}
	c.write(c.sealed(burst...))
	c.expectError(pb.ErrRateLimited)
	c.waitEOF()
}

func TestServerFull(t *testing.T) {
	s := startStack(t, gateway.Config{MaxClients: 1})
	first := s.connect(t, "alice")
	second := s.dial(t)
	second.expectError(pb.ErrServerFull)
	second.waitEOF()

	// The first client is unaffected.
	first.send(pb.MsgHeartbeatReq, nil)
	first.expect(pb.MsgHeartbeatRes)
}

// TCP is a stream: packets can arrive split at any byte, or glued together.
func TestSplitAndCoalescedPackets(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.dial(t)

	// Login delivered one byte per write.
	for _, b := range c.beginLogin("alice") {
		if _, err := c.conn.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	c.expect(pb.MsgLoginRes)
	c.expect(pb.MsgWelcomeRes)

	// Three encrypted requests in a single write are all answered.
	c.write(c.sealed(
		inMsg{pb.MsgListRoomsReq, nil},
		inMsg{pb.MsgHeartbeatReq, pb.MustMarshal(&pb.HeartbeatReq{ClientTimeMs: 7})},
		inMsg{pb.MsgListRoomsReq, nil},
	))

	var got []uint16
	for len(got) < 3 {
		select {
		case m := <-c.msgs:
			got = append(got, m.id)
		case <-time.After(3 * time.Second):
			t.Fatalf("only got %v", got)
		}
	}
	// The gateway answers the heartbeat itself while the room lists come
	// back from the game server, so only their count is guaranteed.
	lists := 0
	for _, id := range got {
		switch id {
		case pb.MsgListRoomsRes:
			lists++
		case pb.MsgHeartbeatRes:
		default:
			t.Fatalf("unexpected message %s in %v", pb.MsgName(id), got)
		}
	}
	if lists != 2 {
		t.Fatalf("want 2 room lists, got %v", got)
	}
}

func TestClientsAreDroppedWhenLobbyServerDies(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.connect(t, "alice")

	s.stopLobby() // the gateway keeps running; only its lobby link dies
	c.expectError(pb.ErrServerUnavailable)
	c.waitEOF()

	// With no lobby server behind it, the gateway turns new connections away
	// instead of accepting clients it cannot serve.
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", s.gwAddr, time.Second)
		if err != nil {
			return // listener gone is fine too
		}
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		id, payload, err := packet.Read(conn, 1<<16)
		conn.Close()
		if err == nil && id == pb.MsgErrorRes {
			var res pb.ErrorRes
			if pb.Unmarshal(payload, &res) == nil && res.Code == pb.ErrServerUnavailable {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway kept accepting clients without a lobby server")
		}
	}
}

// Losing the game server ends the sessions that are in the game. Clients
// waiting in the lobby keep their connection and their room; only starting a
// game fails, and the room stays open for another try.
func TestGameServerDeathOnlyAffectsRooms(t *testing.T) {
	s := startStack(t, gateway.Config{})
	playing := s.connect(t, "alice")
	playGame(playing)
	waiting := s.connect(t, "bob")
	waitingRoom := waiting.createRoom("waiting")

	s.stopGame()
	playing.expectError(pb.ErrServerUnavailable)
	playing.waitEOF()

	// Bob is still in the lobby and can use it.
	waiting.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: 1})
	waiting.expect(pb.MsgHeartbeatRes)
	// Alice's connection ended, so her room is gone from the lobby; bob's is still there.
	waitForRooms(t, waiting, 1)

	// With the game server gone, bob's game cannot start; his room opens again.
	waiting.send(pb.MsgStartGameReq, nil)
	waiting.expectError(pb.ErrNoGameServer)
	waitForRooms(t, waiting, 1)
	waiting.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: 2})
	waiting.expect(pb.MsgHeartbeatRes)
	_ = waitingRoom
}

// waitForRooms polls the lobby until it lists n rooms. Seats are released
// asynchronously (the gateway reports a failed enter after the lobby booked it).
func waitForRooms(t *testing.T, c *testClient, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		c.send(pb.MsgListRoomsReq, nil)
		list := recv[pb.ListRoomsRes](c, pb.MsgListRoomsRes)
		if len(list.Rooms) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lobby lists %d rooms, want %d", len(list.Rooms), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Logging in puts the player in the lobby, not in a room: they can list rooms
// but room traffic is refused until they create or join one.
func TestPlayersWaitInLobbyAfterLogin(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.connect(t, "alice")
	c.send(pb.MsgListRoomsReq, nil)
	if list := recv[pb.ListRoomsRes](c, pb.MsgListRoomsRes); len(list.Rooms) != 0 {
		t.Fatalf("unexpected rooms: %+v", list)
	}
	c.send(pb.MsgMoveReq, &pb.MoveReq{Dx: 1})
	c.expectError(pb.ErrNotInRoom)
	c.send(pb.MsgLeaveRoomReq, nil)
	c.expectError(pb.ErrNotInRoom)

	// After leaving a room the player is back in the lobby and can enter another.
	c.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: "one"})
	first := recv[pb.JoinedRes](c, pb.MsgJoinedRes)
	c.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: "again"})
	c.expectError(pb.ErrAlreadyInRoom)
	c.send(pb.MsgLeaveRoomReq, nil)
	c.expect(pb.MsgLeftRes)
	c.send(pb.MsgMoveReq, &pb.MoveReq{Dx: 1})
	c.expectError(pb.ErrNotInRoom)
	c.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: "two"})
	second := recv[pb.JoinedRes](c, pb.MsgJoinedRes)
	if second.Room.Id == first.Room.Id {
		t.Fatalf("a new room reused ID %s", first.Room.Id)
	}
}

// The lobby mirrors its rooms into the store: a row when a room is created,
// the participant count as people come and go, and status 0 once it is empty.
func TestLobbyPersistsRooms(t *testing.T) {
	s := startStack(t, gateway.Config{})

	alice := s.connect(t, "1001") // numeric player IDs are stored as the creator's uid
	alice.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: "arena", MaxPlayers: 4})
	joined := recv[pb.JoinedRes](alice, pb.MsgJoinedRes)
	roomID, err := strconv.ParseUint(joined.Room.Id, 10, 64)
	if err != nil {
		t.Fatalf("room ID %q is not the numeric database ID", joined.Room.Id)
	}
	waitForRow(t, s.rooms, roomID, func(r store.MemoryRoom) bool {
		return r.Name == "arena" && r.UID == 1001 && r.Participants == 1 && r.Status == store.StatusActive
	})

	bob := s.connect(t, "bob")
	bob.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: joined.Room.Id})
	bob.expect(pb.MsgJoinedRes)
	waitForRow(t, s.rooms, roomID, func(r store.MemoryRoom) bool { return r.Participants == 2 })

	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	waitForRow(t, s.rooms, roomID, func(r store.MemoryRoom) bool { return r.Participants == 1 })

	// Disconnecting is the same as leaving; the last one out deactivates the room.
	alice.conn.Close()
	waitForRow(t, s.rooms, roomID, func(r store.MemoryRoom) bool {
		return r.Status == store.StatusInactive && r.Participants == 0
	})
}

func TestSeveralLobbyServersShareRooms(t *testing.T) {
	s := startStack(t, gateway.Config{})
	gw2 := s.addLobby("lobby-2") // a second lobby server starts while rooms may exist

	alice := s.connect(t, "alice")
	roomID := alice.createRoom("shared")

	bob := dialAddr(t, gw2)
	bob.login("bob")
	bob.send(pb.MsgListRoomsReq, nil)
	list := recv[pb.ListRoomsRes](bob, pb.MsgListRoomsRes)
	if len(list.Rooms) != 1 || list.Rooms[0].Id != roomID || list.Rooms[0].Players != 1 {
		t.Fatalf("the second lobby does not see the first one's room: %+v", list)
	}
	bob.joinRoom(roomID)

	// The seat count is shared too: the room (capacity 2) is full for a third
	// player on either lobby server.
	carol := s.connect(t, "carol")
	carol.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: roomID})
	carol.expectError(pb.ErrRoomFull)

	// Leaving through different lobby servers empties the room, which then
	// drops out of everybody's list.
	bob.send(pb.MsgLeaveRoomReq, nil)
	bob.expect(pb.MsgLeftRes)
	alice.send(pb.MsgLeaveRoomReq, nil)
	alice.expect(pb.MsgLeftRes)
	waitForRooms(t, carol, 0)
}

func TestUserLocationIsTracked(t *testing.T) {
	s := startStack(t, gateway.Config{})
	waitForLocation := func(user string, want registry.Location, present bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			got, ok := s.reg.User(user)
			if ok == present && got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("user %s: location %+v (present=%v), want %+v (present=%v)", user, got, ok, want, present)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	inLobby := registry.Location{Type: "lobby", Server: "lobby-1", Lobby: "lobby-1"}
	inGame := registry.Location{Type: "game", Server: "game-1", Lobby: "lobby-1", Room: "1"}

	c := s.connect(t, "alice")
	waitForLocation("alice", inLobby, true)

	// A waiting room is still the lobby.
	c.createRoom("")
	waitForLocation("alice", inLobby, true)

	c.send(pb.MsgStartGameReq, nil)
	c.expect(pb.MsgMoveToRoomNoti)
	waitForLocation("alice", inGame, true)
	c.enterGame()
	waitForLocation("alice", inGame, true)

	c.send(pb.MsgLeaveRoomReq, nil)
	c.expect(pb.MsgLeftRes)
	waitForLocation("alice", inLobby, true)

	c.conn.Close()
	waitForLocation("alice", registry.Location{}, false)
}

// The game server announces itself in Redis when it starts and withdraws
// when it stops. This goes through the real Redis client and RESP encoding.
func TestGameServerRegistersInRedis(t *testing.T) {
	rs, err := redistest.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	reg, err := registry.OpenRedis(context.Background(), redis.Config{Addr: rs.Addr()})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	gs := gamehost.NewServer(gamehost.Config{
		Game: sandbox.New(), ListenAddr: "127.0.0.1:0", MaxRooms: 77, Name: "game-7", AdvertiseIP: "10.9.8.7", Registry: reg, Logger: quiet,
	})
	if err := gs.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- gs.Serve(ctx) }()

	wantPort := strconv.Itoa(gs.Addr().(*net.TCPAddr).Port)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h := rs.Hash("server:game:game-7")
		if h != nil {
			if h["ip"] != "10.9.8.7" || h["port"] != wantPort || h["max_rooms"] != "77" || h["name"] != "game-7" || h["type"] != "game" {
				t.Fatalf("registration = %v", h)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("game server never registered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := rs.Set("servers:game"); len(got) != 1 || got[0] != "game-7" {
		t.Fatalf("servers:game = %v", got)
	}

	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rs.Hash("server:game:game-7") != nil || len(rs.Set("servers:game")) != 0 {
		t.Fatal("the registration was not removed on shutdown")
	}
}

// If the registration fails, the game server refuses to serve.
func TestGameServerNeedsItsRegistration(t *testing.T) {
	rs, err := redistest.Start()
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.OpenRedis(context.Background(), redis.Config{Addr: rs.Addr()})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	rs.Close() // Redis goes away after the connection check

	gs := gamehost.NewServer(gamehost.Config{Game: sandbox.New(), ListenAddr: "127.0.0.1:0", Name: "game-x", Registry: reg, Logger: quiet})
	if err := gs.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := gs.Serve(ctx); err == nil {
		t.Fatal("Serve returned nil although the registration failed")
	}
}

func waitForRow(t *testing.T, m *store.Memory, id uint64, ok func(store.MemoryRoom) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if r, found := m.Snapshot()[id]; found && ok(r) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("room %d never reached the expected state: %+v", id, m.Snapshot()[id])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- encryption ----

// recorder is a TCP relay that keeps a copy of every byte that passes.
type recorder struct {
	addr string
	mu   sync.Mutex
	c2s  bytes.Buffer // client -> gateway
	s2c  bytes.Buffer // gateway -> client
}

func (r *recorder) snapshot() (c2s, s2c []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.c2s.Bytes()...), append([]byte(nil), r.s2c.Bytes()...)
}

func startRecorder(t *testing.T, target string) *recorder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	r := &recorder{addr: ln.Addr().String()}
	go func() {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", target)
		if err != nil {
			client.Close()
			return
		}
		t.Cleanup(func() { client.Close(); server.Close() })
		pipe := func(dst, src net.Conn, rec *bytes.Buffer) {
			buf := make([]byte, 4096)
			for {
				n, err := src.Read(buf)
				if n > 0 {
					r.mu.Lock()
					rec.Write(buf[:n])
					r.mu.Unlock()
					if _, werr := dst.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}
		go pipe(server, client, &r.c2s)
		pipe(client, server, &r.s2c)
	}()
	return r
}

// After login nothing readable may cross the wire, in either direction.
func TestTrafficIsEncrypted(t *testing.T) {
	s := startStack(t, gateway.Config{})
	rec := startRecorder(t, s.gwAddr)

	c := dialAddr(t, rec.addr)
	c.login("alice")
	const room, chat = "hidden-room-name-xyz", "top-secret-chat-text-12345"
	c.createRoom(room)
	c.send(pb.MsgStartGameReq, nil)
	c.expect(pb.MsgMoveToRoomNoti)
	c.enterGame()
	c.send(pb.MsgChatReq, &pb.ChatReq{Text: chat})
	c.expect(pb.MsgChatNoti) // the echo proves the bytes have crossed the relay both ways

	c2s, s2c := rec.snapshot()
	// Control: the relay does capture real bytes, and the login packet (token
	// included) is the one thing that is still readable. See the README.
	if !bytes.Contains(c2s, []byte("alice")) {
		t.Fatal("control failed: the recorder did not see the plaintext login")
	}
	for _, secret := range []string{room, chat} {
		if bytes.Contains(c2s, []byte(secret)) {
			t.Errorf("%q visible in client->gateway traffic", secret)
		}
		if bytes.Contains(s2c, []byte(secret)) {
			t.Errorf("%q visible in gateway->client traffic", secret)
		}
	}
	// Even the player ID in WELCOME_RES is encrypted.
	if bytes.Contains(s2c, []byte("alice")) {
		t.Error("player ID visible in gateway->client traffic")
	}
}

// Packets after login must be encrypted; plaintext is refused.
func TestPlaintextAfterLoginIsRejected(t *testing.T) {
	s := startStack(t, gateway.Config{})
	for _, tc := range []struct {
		player  string
		payload []byte // too short to even hold a tag / long enough to be tried and fail authentication
	}{
		{"short", nil},
		{"long", bytes.Repeat([]byte("x"), 40)},
	} {
		c := s.connect(t, tc.player)
		c.write(mustPacket(pb.MsgChatReq, tc.payload))
		c.expectError(pb.ErrBadMessage)
		c.waitEOF()
	}
}

func TestTamperedPacketClosesConnection(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.connect(t, "alice")
	// A valid packet still works...
	c.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: 1})
	c.expect(pb.MsgHeartbeatRes)
	// ...but one flipped bit does not.
	pkt := c.sealed(inMsg{pb.MsgHeartbeatReq, pb.MustMarshal(&pb.HeartbeatReq{ClientTimeMs: 2})})
	pkt[len(pkt)-1] ^= 1
	c.write(pkt)
	c.expectError(pb.ErrBadMessage)
	c.waitEOF()
}

func TestReplayedPacketClosesConnection(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.connect(t, "alice")
	pkt := c.sealed(inMsg{pb.MsgHeartbeatReq, pb.MustMarshal(&pb.HeartbeatReq{ClientTimeMs: 1})})
	c.write(pkt)
	c.expect(pb.MsgHeartbeatRes)
	c.write(pkt) // the same bytes again
	c.expectError(pb.ErrBadMessage)
	c.waitEOF()
}

// A login without a usable key is refused, even with a valid token.
func TestLoginNeedsValidPublicKey(t *testing.T) {
	s := startStack(t, gateway.Config{})
	for name, pub := range map[string][]byte{
		"missing":   nil,
		"too short": make([]byte, 31),
		"low order": make([]byte, 32), // all-zero point: no usable shared secret
	} {
		c := s.dial(t)
		c.write(mustPacket(pb.MsgLoginReq, pb.MustMarshal(&pb.LoginReq{Token: "alice", ClientPub: pub})))
		if res := c.expectError(pb.ErrBadMessage); res.RequestId != uint32(pb.MsgLoginReq) {
			t.Fatalf("%s: request_id = %d", name, res.RequestId)
		}
		c.waitEOF()
	}
}
