package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/games/sanctum"
	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/iam"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/store"
)

// fakeIAM is the part of kotlin-iam the gateway calls, with the same paths,
// status codes and JSON fields.
type fakeIAM struct {
	srv *httptest.Server

	mu          sync.Mutex
	tokens      map[string]string // access token -> account ID
	accounts    map[string]*fakeAccount
	nextUsed    int64
	charged     []fakeCharge
	refunded    []int64
	quotaChecks int // access checks that asked about a game's cost (?seconds=)
}

type fakeAccount struct {
	email    string
	verified bool
	reason   string // access check reason; "" = allowed
	retry    int    // >0: charging answers 429 with this retryAfterSeconds
}

type fakeCharge struct {
	user    string
	seconds int64
	key     string
}

func newFakeIAM(t *testing.T) *fakeIAM {
	f := &fakeIAM{tokens: map[string]string{}, accounts: map[string]*fakeAccount{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIAM) add(id, email, token string) *fakeAccount {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := &fakeAccount{email: email, verified: true}
	f.accounts[id] = a
	f.tokens[token] = id
	return a
}

func (f *fakeIAM) set(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }

func (f *fakeIAM) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	acc := f.accounts[id]
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/auth/me":
		reply(200, map[string]any{"id": id, "email": acc.email, "emailVerified": acc.verified})
	case r.Method == http.MethodGet && r.URL.Path == "/api/usage/services/GAME/access":
		res := map[string]any{"allowed": acc.reason == "", "serviceCode": "GAME", "hourlyRemainingSeconds": nil, "dailyRemainingSeconds": 900}
		if acc.reason != "" {
			res["reason"] = acc.reason
		}
		// With ?seconds= the quota is checked too, like consuming would.
		if r.URL.Query().Get("seconds") != "" {
			f.quotaChecks++
		}
		if r.URL.Query().Get("seconds") != "" && acc.reason == "" && acc.retry > 0 {
			res["allowed"], res["reason"], res["retryAfterSeconds"] = false, "quota_exceeded", acc.retry
		}
		reply(200, res)
	case r.Method == http.MethodPost && r.URL.Path == "/api/usage/services/GAME":
		var req struct {
			Seconds    int64  `json:"seconds"`
			RequestKey string `json:"requestKey"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if acc.reason != "" && acc.reason != "quota_exhausted" {
			reply(403, map[string]any{"error": acc.reason})
			return
		}
		if acc.retry > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(acc.retry))
			reply(429, map[string]any{"error": "quota_exceeded", "window": "HOURLY", "retryAfterSeconds": acc.retry})
			return
		}
		f.nextUsed++
		f.charged = append(f.charged, fakeCharge{id, req.Seconds, req.RequestKey})
		reply(200, map[string]any{"usageId": f.nextUsed, "serviceCode": "GAME", "seconds": req.Seconds, "duplicate": false, "hourlyRemainingSeconds": nil, "dailyRemainingSeconds": 720})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/refund"):
		n, _ := strconv.ParseInt(strings.Split(r.URL.Path, "/")[3], 10, 64)
		f.refunded = append(f.refunded, n)
		reply(200, map[string]any{})
	default:
		reply(404, map[string]any{"error": "not_found"})
	}
}

// iamStack starts the stack with the gateway's reuse of quota checks turned off,
// so a test can change the plan between two requests.
func iamStack(t *testing.T, f *fakeIAM) *stack { return iamStackTTL(t, f, -1) }

func iamStackTTL(t *testing.T, f *fakeIAM, ttl time.Duration) *stack {
	users := store.NewMemoryUsers()
	return startStackWith(t, gateway.Config{IAM: &gateway.IAM{
		Client: &iam.Client{BaseURL: f.srv.URL}, Users: users, UsageSeconds: 180, QuotaCacheTTL: ttl,
	}}, func(*gamehost.Config) {})
}

const (
	aliceID = "11111111-1111-4111-8111-111111111111"
	bobID   = "22222222-2222-4222-8222-222222222222"
)

func TestIAMLogin(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-alice")
	f.add(bobID, "bob@example.com", "tok-bob")
	f.add("33333333-3333-4333-8333-333333333333", "noseat@example.com", "tok-noseat").reason = "no_seat"
	f.add("44444444-4444-4444-8444-444444444444", "full@example.com", "tok-full").reason = "quota_exhausted"
	f.add("55555555-5555-4555-8555-555555555555", "unverified@example.com", "tok-unverified").verified = false
	s := iamStack(t, f)

	// The player ID is the number the account got on its first login, and it stays.
	alice := s.dial(t)
	if w := alice.login("tok-alice"); w.PlayerId != "1" {
		t.Fatalf("alice is %q, want 1", w.PlayerId)
	}
	bob := s.dial(t)
	if w := bob.login("tok-bob"); w.PlayerId != "2" {
		t.Fatalf("bob is %q, want 2", w.PlayerId)
	}
	alice2 := s.dial(t)
	if w := alice2.login("tok-alice"); w.PlayerId != "1" {
		t.Fatalf("alice again is %q, want 1", w.PlayerId)
	}

	// Rejected: unknown token, unverified email, no seat for the service.
	for token, code := range map[string]pb.ErrorCode{
		"tok-unknown":    pb.ErrUnauthorized,
		"tok-unverified": pb.ErrUnauthorized,
		"tok-noseat":     pb.ErrServiceDenied,
	} {
		c := s.dial(t)
		c.write(c.beginLogin(token))
		c.expectError(code)
		c.waitEOF()
	}

	// A used-up quota only stops entering a game, not the login.
	full := s.dial(t)
	full.login("tok-full")
}

func TestIAMUserInfoAndTokenUpdate(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-1")
	f.add(bobID, "bob@example.com", "tok-bob")
	s := iamStack(t, f)
	alice := s.dial(t)
	alice.login("tok-1")

	// The account behind the connection, looked up in IAM on every request.
	alice.send(pb.MsgUserInfoReq, nil)
	info := recv[pb.UserInfoRes](alice, pb.MsgUserInfoRes)
	if info.UserId != aliceID || info.PlayerId != "1" || info.Email != "alice@example.com" || !info.Allowed ||
		info.HourlyRemainingSeconds != -1 || info.DailyRemainingSeconds != 900 {
		t.Fatalf("user info: %+v", info)
	}
	// Asking again at once is turned away so one client cannot hammer IAM.
	alice.send(pb.MsgUserInfoReq, nil)
	alice.expectError(pb.ErrRateLimited)

	// IAM replaces the access token: the old one stops working, so a lookup
	// says the token expired until the client sends the new one.
	time.Sleep(1100 * time.Millisecond)
	f.set(func() { delete(f.tokens, "tok-1"); f.tokens["tok-2"] = aliceID })
	alice.send(pb.MsgUserInfoReq, nil)
	if e := alice.expectError(pb.ErrUnauthorized); !strings.Contains(e.Message, "TOKEN_UPDATE_REQ") {
		t.Fatalf("message: %q", e.Message)
	}
	time.Sleep(1100 * time.Millisecond)
	alice.send(pb.MsgTokenUpdateReq, &pb.TokenUpdateReq{Token: "tok-2"})
	if info := recv[pb.UserInfoRes](alice, pb.MsgUserInfoRes); info.UserId != aliceID {
		t.Fatalf("after update: %+v", info)
	}

	// A token that IAM does not know is refused and the current one stays.
	time.Sleep(1100 * time.Millisecond)
	alice.send(pb.MsgTokenUpdateReq, &pb.TokenUpdateReq{Token: "tok-bogus"})
	alice.expectError(pb.ErrUnauthorized)
	time.Sleep(1100 * time.Millisecond)
	alice.send(pb.MsgUserInfoReq, nil)
	alice.expect(pb.MsgUserInfoRes)

	// Another account's token cannot be put on this connection.
	time.Sleep(1100 * time.Millisecond)
	alice.send(pb.MsgTokenUpdateReq, &pb.TokenUpdateReq{Token: "tok-bob"})
	alice.expectError(pb.ErrUnauthorized)
	alice.waitEOF()
}

func TestIAMEnteringAGameChargesThePlan(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-alice")
	bobAcc := f.add(bobID, "bob@example.com", "tok-bob")
	s := iamStack(t, f)

	alice, bob := s.dial(t), s.dial(t)
	alice.login("tok-alice")
	bob.login("tok-bob")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	f.mu.Lock()
	if len(f.charged) != 0 {
		t.Fatalf("logging in and waiting in the lobby must not charge: %+v", f.charged)
	}
	f.mu.Unlock()
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)

	// Bob's plan has no quota left for an hour and a half: he is told when it
	// will allow it and goes back to the lobby, where he can stay. Nothing is
	// charged for him.
	f.set(func() { bobAcc.retry = 5400 })
	bob.send(pb.MsgEnterGameReq, nil)
	e := bob.expectError(pb.ErrQuotaExceeded)
	if e.RetryAfterSeconds != 5400 || e.RequestId != uint32(pb.MsgEnterGameReq) {
		t.Fatalf("error: %+v", e)
	}
	bob.expect(pb.MsgLeftRes)
	bob.send(pb.MsgListRoomsReq, nil) // the lobby itself is open to him
	bob.expect(pb.MsgListRoomsRes)

	// Alice enters: her plan is charged the game's length, once, under her own account.
	alice.enterGame()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.charged) != 1 || f.charged[0].user != aliceID || f.charged[0].seconds != 180 || f.charged[0].key == "" || len(f.refunded) != 0 {
		t.Fatalf("charges: %+v, refunds: %v", f.charged, f.refunded)
	}
}

// A player who comes back to the room that was charged already (the
// connection failed and the player logged in again) is not charged twice.
func TestIAMComingBackToTheSameRoomIsNotChargedAgain(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-alice")
	f.add(bobID, "bob@example.com", "tok-bob")
	s := iamStack(t, f)

	alice, bob := s.dial(t), s.dial(t)
	alice.login("tok-alice")
	bob.login("tok-bob")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)

	// The first ENTER_GAME_REQ is charged. Say the connection broke before the
	// answer reached bob: the same player asks again on a new connection.
	bob.send(pb.MsgEnterGameReq, nil)
	bob.expect(pb.MsgEnterGameRes)
	bob.conn.Close()
	time.Sleep(200 * time.Millisecond)
	f.mu.Lock()
	if len(f.charged) != 1 {
		t.Fatalf("first entry: %+v", f.charged)
	}
	f.mu.Unlock()

	// Alice enters too: one charge per player.
	alice.send(pb.MsgEnterGameReq, nil)
	alice.expect(pb.MsgEnterGameRes)
	f.mu.Lock()
	n := len(f.charged)
	f.mu.Unlock()
	if n != 2 {
		t.Fatalf("charges: %d, want 2 (one per player)", n)
	}

	// Bob logs in again: his place in the game is kept, so entering the same
	// room asks IAM for nothing (the game server then decides about him).
	bob2 := s.dial(t)
	bob2.login("tok-bob")
	bob2.send(pb.MsgEnterGameReq, nil)
	time.Sleep(300 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.charged) != 2 {
		t.Fatalf("coming back charged again: %+v", f.charged)
	}
}

func TestIAMEnteringIsDeniedWithoutAccess(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-alice")
	bobAcc := f.add(bobID, "bob@example.com", "tok-bob")
	s := iamStack(t, f)
	alice, bob := s.dial(t), s.dial(t)
	alice.login("tok-alice")
	bob.login("tok-bob")
	id := alice.createRoom("arena")
	bob.joinRoom(id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)

	// The seat is taken away after the login (IAM's rule decides at the charge).
	f.set(func() { bobAcc.reason = "no_seat" })
	bob.send(pb.MsgEnterGameReq, nil)
	if e := bob.expectError(pb.ErrServiceDenied); !strings.Contains(e.Message, "no_seat") {
		t.Fatalf("message: %q", e.Message)
	}
	bob.expect(pb.MsgLeftRes) // back in the lobby
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.charged) != 0 {
		t.Fatalf("charged: %+v", f.charged)
	}
}

// A player whose plan does not allow a game now cannot create or join a room,
// or start a game: the request is answered with the time to wait and never
// reaches the lobby.
func TestIAMQuotaBlocksRoomsAndStarts(t *testing.T) {
	f := newFakeIAM(t)
	aliceAcc := f.add(aliceID, "alice@example.com", "tok-alice")
	bobAcc := f.add(bobID, "bob@example.com", "tok-bob")
	s := iamStack(t, f)
	alice, bob := s.dial(t), s.dial(t)
	alice.login("tok-alice")
	bob.login("tok-bob")

	// Bob has no quota: he cannot create a room, and a room that is there is closed to him.
	f.set(func() { bobAcc.retry = 1200 })
	bob.send(pb.MsgCreateRoomReq, &pb.CreateRoomReq{Name: "mine"})
	if e := bob.expectError(pb.ErrQuotaExceeded); e.RetryAfterSeconds != 1200 || e.RequestId != uint32(pb.MsgCreateRoomReq) {
		t.Fatalf("create: %+v", e)
	}
	id := alice.createRoom("arena")
	bob.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: id})
	bob.expectError(pb.ErrQuotaExceeded)
	bob.send(pb.MsgListRoomsReq, nil) // looking at the lobby is fine
	if rooms := recv[pb.ListRoomsRes](bob, pb.MsgListRoomsRes); len(rooms.Rooms) != 1 || rooms.Rooms[0].Players != 1 {
		t.Fatalf("rooms: %+v", rooms.Rooms)
	}

	// The creator's quota can run out before the start too: the start is refused and the room stays.
	f.set(func() { aliceAcc.retry = 60 })
	alice.send(pb.MsgStartGameReq, nil)
	if e := alice.expectError(pb.ErrQuotaExceeded); e.RetryAfterSeconds != 60 {
		t.Fatalf("start: %+v", e)
	}
	f.set(func() { aliceAcc.retry = 0; bobAcc.retry = 0 })
	bob.joinRoom(id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)
}

// A game server that turns the player away after they were charged gives the
// charge back: the player only paid for a game they never got into.
func TestIAMTurnedAwayEntryIsRefunded(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-alice")
	s := iamStack(t, f)
	alice := s.dial(t)
	alice.login("tok-alice")

	// Redis says the game is on game-1, but that server holds no room for her.
	if err := s.reg.SetUserGame(context.Background(), "1", "game-1", "999"); err != nil {
		t.Fatal(err)
	}
	alice.send(pb.MsgEnterGameReq, nil)
	alice.expect(pb.MsgMoveToLobbyNoti)
	waitFor(t, "the charge to be given back", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.refunded) == 1
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.charged) != 1 || f.refunded[0] != 1 {
		t.Fatalf("charges %+v, refunds %v", f.charged, f.refunded)
	}
}

// Creating, joining and starting ask IAM about the plan, but a client that
// sends them in a row does not make the gateway call IAM every time.
func TestIAMQuotaCheckIsReusedForAMoment(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-alice")
	s := iamStackTTL(t, f, 0) // the default
	alice := s.dial(t)
	alice.login("tok-alice")

	for i := 0; i < 5; i++ {
		alice.send(pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: "nowhere"})
	}
	for i := 0; i < 5; i++ {
		alice.expectError(pb.ErrRoomNotFound)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.quotaChecks != 1 {
		t.Fatalf("IAM was asked %d times for 5 requests", f.quotaChecks)
	}
}

// A sanctum game that ends before it began, because the other player never
// came, costs the player who did come nothing.
func TestIAMGameThatNeverBeganIsRefunded(t *testing.T) {
	f := newFakeIAM(t)
	f.add(aliceID, "alice@example.com", "tok-alice")
	f.add(bobID, "bob@example.com", "tok-bob")
	s := startStackWith(t, gateway.Config{IAM: &gateway.IAM{
		Client: &iam.Client{BaseURL: f.srv.URL}, Users: store.NewMemoryUsers(), UsageSeconds: 180, QuotaCacheTTL: -1,
	}}, func(c *gamehost.Config) {
		c.Game = sanctum.New(sanctum.Config{WaitTime: time.Second, PlaceTime: time.Second, TurnTime: time.Second, GameTime: time.Minute, Reward: 100})
	})
	alice, bob := s.dial(t), s.dial(t)
	alice.login("tok-alice")
	bob.login("tok-bob")

	id := alice.createRoom("arena")
	bob.joinRoom(id)
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)
	alice.enterGame() // bob stays away: one character is not a game

	if end := recv[pb.SanctumEndNoti](alice, pb.MsgSanctumEndNoti); end.Reason != pb.SanctumEndReason_SANCTUM_END_NOT_ENOUGH_PLAYERS {
		t.Fatalf("end: %+v", end)
	}
	waitFor(t, "the charge to be given back", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.refunded) == 1
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.charged) != 1 || f.charged[0].user != aliceID {
		t.Fatalf("charges: %+v", f.charged)
	}
}
