// Package e2e runs a real gateway and game server in-process and drives them
// with raw TCP clients speaking length-prefixed protobuf packets. After login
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
	"sync"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/game"
	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/packet"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/secure"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type stack struct {
	gwAddr   string
	stopGame context.CancelFunc // stops only the game server
}

func startStack(t *testing.T, gwCfg gateway.Config) *stack {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	gs := game.NewServer(game.Config{ListenAddr: "127.0.0.1:0", TickRate: 50, Logger: quiet})
	if err := gs.Listen(); err != nil {
		t.Fatal(err)
	}
	gameCtx, stopGame := context.WithCancel(ctx)
	go gs.Serve(gameCtx)

	gwCfg.ListenAddr = "127.0.0.1:0"
	gwCfg.BackendAddr = gs.Addr().String()
	gwCfg.Logger = quiet
	if gwCfg.Auth == nil {
		gwCfg.Auth = gateway.DevAuth{}
	}
	gw := gateway.New(gwCfg)
	if err := gw.Listen(); err != nil {
		t.Fatal(err)
	}
	go gw.Serve(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for !gw.BackendUp() {
		if time.Now().After(deadline) {
			t.Fatal("gateway never connected to the game server")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &stack{gwAddr: gw.Addr().String(), stopGame: stopGame}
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

	alice := s.connect(t, "alice")
	alice.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: "arena", MaxPlayers: 2})
	joined := recv[pb.JoinedRes](alice, pb.MsgJoinedRes)
	if joined.Room == nil || joined.Room.Name != "arena" || joined.Room.MaxPlayers != 2 || len(joined.Players) != 1 {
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
	bobJoined := recv[pb.JoinedRes](bob, pb.MsgJoinedRes)
	if len(bobJoined.Players) != 2 {
		t.Fatalf("bob should see 2 players, got %d", len(bobJoined.Players))
	}
	if ev := recv[pb.PlayerEvent](alice, pb.MsgPlayerJoinedNoti); ev.PlayerId != "bob" {
		t.Fatalf("alice was told %q joined", ev.PlayerId)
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

	// Movement is simulated by the server and broadcast to the room.
	start, _ := findPlayer(bobJoined.Players, "bob")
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

	// An empty room is removed.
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

	// Inside a room the room's own router answers.
	c.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{})
	c.expect(pb.MsgJoinedRes)
	c.send(1150, nil) // in the room range, but nothing handles it
	c.expectError(pb.ErrUnknownMessage)
	c.sendRaw(pb.MsgMoveReq, []byte{0xff})
	c.expectError(pb.ErrBadMessage)
	c.send(pb.MsgMoveReq, &pb.MoveReq{Dx: float32(math.NaN())})
	c.expectError(pb.ErrBadMessage)
	c.send(pb.MsgMoveReq, &pb.MoveReq{Dx: float32(math.Inf(1))})
	c.expectError(pb.ErrBadMessage)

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

func TestClientsAreDroppedWhenGameServerDies(t *testing.T) {
	s := startStack(t, gateway.Config{})
	c := s.connect(t, "alice")

	s.stopGame() // the gateway keeps running; only its backend link dies
	c.expectError(pb.ErrServerUnavailable)
	c.waitEOF()

	// With no game server behind it, the gateway turns new connections away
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
			t.Fatal("gateway kept accepting clients without a game server")
		}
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
	c.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: room})
	c.expect(pb.MsgJoinedRes)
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
