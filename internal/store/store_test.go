package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestMemoryStore(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	a, _ := m.Create(ctx, "a", 7)
	b, _ := m.Create(ctx, "b", 8)
	if a == b || a == 0 {
		t.Fatalf("ids must be distinct and non-zero: %d %d", a, b)
	}

	r, err := m.Join(ctx, a, 2)
	if err != nil || r.Name != "a" || r.Participants != 2 {
		t.Fatalf("join: %+v %v", r, err)
	}
	if _, err := m.Join(ctx, a, 2); !errors.Is(err, ErrRoomFull) {
		t.Fatalf("want ErrRoomFull, got %v", err)
	}
	if _, err := m.Join(ctx, 999, 2); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("want ErrRoomNotFound, got %v", err)
	}

	_ = m.Leave(ctx, a) // 1 left: still active
	if snap := m.Snapshot(); snap[a].Status != StatusActive || snap[a].Participants != 1 || snap[a].UID != 7 {
		t.Fatalf("room a: %+v", snap[a])
	}
	_ = m.Leave(ctx, a) // last one out
	_ = m.Leave(ctx, a) // leaving again does not underflow
	if snap := m.Snapshot(); snap[a].Status != StatusInactive || snap[a].Participants != 0 {
		t.Fatalf("room a should be inactive and empty: %+v", snap[a])
	}
	if _, err := m.Join(ctx, a, 2); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("an inactive room must not be joinable, got %v", err)
	}

	list, _ := m.ListActive(ctx, 10)
	if len(list) != 1 || list[0].ID != b || list[0].Participants != 1 {
		t.Fatalf("active rooms: %+v", list)
	}
}

// The last seat goes to exactly one of two concurrent joiners.
func TestMemoryJoinIsAtomic(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	id, _ := m.Create(ctx, "x", 1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	joined := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Join(ctx, id, 3); err == nil {
				mu.Lock()
				joined++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if joined != 2 {
		t.Fatalf("%d joined a room with 2 free seats", joined)
	}
}

func TestWorkerRunsJobsInOrderAndFlushesOnShutdown(t *testing.T) {
	w := NewWorker(16, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()

	var mu sync.Mutex
	var got []int
	for i := 0; i < 5; i++ {
		i := i
		if !w.Submit(func(context.Context) { mu.Lock(); got = append(got, i); mu.Unlock() }) {
			t.Fatal("queue unexpectedly full")
		}
	}
	cancel() // queued jobs must still run
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("ran %v", got)
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("jobs ran out of order: %v", got)
		}
	}
}

func TestWorkerQueueFull(t *testing.T) {
	w := NewWorker(1, nil) // not running, so nothing drains
	if !w.Submit(func(context.Context) {}) {
		t.Fatal("first job should fit")
	}
	if w.Submit(func(context.Context) {}) {
		t.Fatal("second job should be refused")
	}
}

// startScenario is run against every Rooms implementation (the MySQL one from
// the integration test), so both agree on how a game start behaves.
func startScenario(t *testing.T, ctx context.Context, s Rooms, ownerUID uint64) {
	t.Helper()
	id, err := s.Create(ctx, "arena", ownerUID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Join(ctx, id, 4); err != nil {
		t.Fatal(err)
	}

	// Verification comes first: wrong owner, unknown room, and a room that is
	// gone are all refused without changing the room.
	if _, err := s.Start(ctx, id, ownerUID+1); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("a stranger starting the game: %v", err)
	}
	if _, err := s.Start(ctx, id+1_000_000_000, ownerUID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("unknown room: %v", err)
	}
	if list, _ := s.ListActive(ctx, 1000); !containsRoom(list, id) {
		t.Fatal("a refused start must leave the room in the list")
	}

	r, err := s.Start(ctx, id, ownerUID)
	if err != nil || r.ID != id || r.Name != "arena" || r.Participants != 2 {
		t.Fatalf("start: %+v %v", r, err)
	}
	if _, err := s.Start(ctx, id, ownerUID); !errors.Is(err, ErrRoomStarted) {
		t.Fatalf("starting twice: %v", err)
	}
	if _, err := s.Start(ctx, id, ownerUID+1); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("a stranger starting a started game: %v", err)
	}
	if _, err := s.Join(ctx, id, 4); !errors.Is(err, ErrRoomStarted) {
		t.Fatalf("joining a started game: %v", err)
	}
	if list, _ := s.ListActive(ctx, 1000); containsRoom(list, id) {
		t.Fatal("a started game must leave the room list")
	}

	// The game could not be launched: the room is open again, once.
	if err := s.Reopen(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.Reopen(ctx, id); err != nil { // not playing: nothing to undo
		t.Fatal(err)
	}
	if list, _ := s.ListActive(ctx, 1000); !containsRoom(list, id) {
		t.Fatal("a reopened room must be listed again")
	}
	if _, err := s.Join(ctx, id, 4); err != nil {
		t.Fatalf("joining a reopened room: %v", err)
	}

	// A playing room goes inactive when the last player leaves.
	if _, err := s.Start(ctx, id, ownerUID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		_ = s.Leave(ctx, id)
	}
	if err := s.Reopen(ctx, id); err != nil { // an inactive room stays inactive
		t.Fatal(err)
	}
	if _, err := s.Join(ctx, id, 4); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("joining an emptied room: %v", err)
	}
	if _, err := s.Start(ctx, id, ownerUID); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("starting an emptied room: %v", err)
	}
}

func containsRoom(list []Room, id uint64) bool {
	for _, r := range list {
		if r.ID == id {
			return true
		}
	}
	return false
}

// leaveScenario is run against every Rooms implementation: leaving and
// disbanding work on a waiting room only.
func leaveScenario(t *testing.T, ctx context.Context, s Rooms, ownerUID uint64) {
	t.Helper()
	id, _ := s.Create(ctx, "arena", ownerUID)
	s.Join(ctx, id, 4)
	s.Join(ctx, id, 4)

	r, err := s.LeaveWaiting(ctx, id)
	if err != nil || r.Participants != 2 || r.Name != "arena" {
		t.Fatalf("leave from a waiting room: %+v %v", r, err)
	}
	if err := s.Disband(ctx, id); err != nil {
		t.Fatalf("disband: %v", err)
	}
	if list, _ := s.ListActive(ctx, 1000); containsRoom(list, id) {
		t.Fatal("a disbanded room must leave the list")
	}
	if _, err := s.Join(ctx, id, 4); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("joining a disbanded room: %v", err)
	}
	if err := s.Disband(ctx, id); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("disbanding twice: %v", err)
	}
	if _, err := s.LeaveWaiting(ctx, id); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("leaving a disbanded room: %v", err)
	}
	if _, err := s.LeaveWaiting(ctx, id+1_000_000_000); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("leaving an unknown room: %v", err)
	}

	// The last player leaving also closes the room.
	solo, _ := s.Create(ctx, "solo", ownerUID)
	if r, err := s.LeaveWaiting(ctx, solo); err != nil || r.Participants != 0 {
		t.Fatalf("last one out: %+v %v", r, err)
	}
	if list, _ := s.ListActive(ctx, 1000); containsRoom(list, solo) {
		t.Fatal("an emptied room must leave the list")
	}

	// A playing room refuses both and stays as it is.
	g, _ := s.Create(ctx, "game", ownerUID)
	s.Join(ctx, g, 4)
	if _, err := s.Start(ctx, g, ownerUID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LeaveWaiting(ctx, g); !errors.Is(err, ErrRoomStarted) {
		t.Fatalf("leaving a playing room: %v", err)
	}
	if err := s.Disband(ctx, g); !errors.Is(err, ErrRoomStarted) {
		t.Fatalf("disbanding a playing room: %v", err)
	}
	if err := s.Reopen(ctx, g); err != nil { // still playing, so it can be reopened
		t.Fatal(err)
	}
	r, err = s.Join(ctx, g, 4)
	if err != nil || r.Participants != 3 {
		t.Fatalf("a refused leave and disband must not change the count: %+v %v", r, err)
	}
}

func TestMemoryLeaveWaitingAndDisband(t *testing.T) {
	leaveScenario(t, context.Background(), NewMemory(), 7)
}

func TestMemoryStart(t *testing.T) { startScenario(t, context.Background(), NewMemory(), 7) }

// Of several concurrent starts of one room exactly one wins.
func TestMemoryStartHappensOnce(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	id, _ := m.Create(ctx, "r", 7)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Start(ctx, id, 7); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d starts succeeded", wins)
	}
}

// finishScenario is shared by the in-memory and the MySQL store: Finish closes
// a waiting and a playing room, and closing twice (or an unknown room) is fine.
func finishScenario(t *testing.T, ctx context.Context, s Rooms, uid uint64) {
	t.Helper()
	waiting, err := s.Create(ctx, "w", uid)
	if err != nil {
		t.Fatal(err)
	}
	playing, err := s.Create(ctx, "p", uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, playing, uid); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint64{waiting, playing, playing, 987654321} {
		if err := s.Finish(ctx, id); err != nil {
			t.Fatalf("Finish(%d): %v", id, err)
		}
	}
	for _, id := range []uint64{waiting, playing} {
		if _, err := s.Join(ctx, id, 8); !errors.Is(err, ErrRoomNotFound) {
			t.Fatalf("room %d is still open after Finish: %v", id, err)
		}
	}
}

func TestMemoryFinishClosesAnyRoom(t *testing.T) {
	finishScenario(t, context.Background(), NewMemory(), 7)
}

func TestMemoryUsersKeepTheirNumber(t *testing.T) {
	u := NewMemoryUsers()
	ctx := context.Background()
	a, _ := u.Resolve(ctx, "aaaa")
	b, _ := u.Resolve(ctx, "bbbb")
	again, _ := u.Resolve(ctx, "aaaa")
	if a == 0 || a == b || again != a {
		t.Fatalf("a=%d b=%d again=%d", a, b, again)
	}
	if id, ok, _ := u.Lookup(ctx, b); !ok || id != "bbbb" {
		t.Fatalf("lookup b: %q %v", id, ok)
	}
	if _, ok, _ := u.Lookup(ctx, 99); ok {
		t.Fatal("unknown uid found")
	}
}

// A room with its own capacity takes at most that many players, never more
// than the lobby's capacity, and starts only when every seat is taken.
func TestMemoryRoomCapacity(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	id, err := m.CreateWithMax(ctx, "four", 7, 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, id, 7); !errors.Is(err, ErrRoomNotFull) {
		t.Fatalf("want ErrRoomNotFull with 1/4, got %v", err)
	}
	for i := 2; i <= 4; i++ {
		r, err := m.Join(ctx, id, 8) // lobby capacity 8, room capacity 4
		if err != nil || r.Participants != uint32(i) || r.Max != 4 {
			t.Fatalf("join %d: %+v %v", i, r, err)
		}
	}
	if _, err := m.Join(ctx, id, 8); !errors.Is(err, ErrRoomFull) {
		t.Fatalf("want ErrRoomFull at 4/4, got %v", err)
	}
	list, _ := m.ListActive(ctx, 10)
	if len(list) != 1 || list[0].Max != 4 {
		t.Fatalf("list: %+v", list)
	}
	if r, err := m.Start(ctx, id, 7); err != nil || r.Max != 4 || r.Participants != 4 {
		t.Fatalf("start when full: %+v %v", r, err)
	}

	// The lobby's capacity still caps a room that asks for more.
	big, _ := m.CreateWithMax(ctx, "big", 7, 6)
	if _, err := m.Join(ctx, big, 2); err != nil { // 2/2
		t.Fatal(err)
	}
	if _, err := m.Join(ctx, big, 2); !errors.Is(err, ErrRoomFull) {
		t.Fatalf("want ErrRoomFull at the lobby capacity, got %v", err)
	}

	// A room without its own capacity starts with any number of players.
	free, _ := m.Create(ctx, "free", 7)
	if _, err := m.Start(ctx, free, 7); err != nil {
		t.Fatalf("room without capacity: %v", err)
	}
}

// StartNow starts a room that is not full (the lobby's waiting time is over);
// Join and LeaveWaiting tell how old the room is.
func TestMemoryStartNow(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	id, _ := m.CreateWithMax(ctx, "four", 7, 4)
	if _, err := m.Start(ctx, id, 7); !errors.Is(err, ErrRoomNotFull) {
		t.Fatalf("want ErrRoomNotFull, got %v", err)
	}
	r, err := m.Join(ctx, id, 8)
	if err != nil || r.Age < 0 || r.Age > time.Minute {
		t.Fatalf("join: %+v %v", r, err)
	}
	if _, err := m.StartNow(ctx, id+99, 7); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("want ErrRoomNotFound, got %v", err)
	}
	if _, err := m.StartNow(ctx, id, 8); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("want ErrNotOwner, got %v", err)
	}
	got, err := m.StartNow(ctx, id, 7)
	if err != nil || got.Participants != 2 || got.Max != 4 {
		t.Fatalf("start now: %+v %v", got, err)
	}
	if _, err := m.StartNow(ctx, id, 7); !errors.Is(err, ErrRoomStarted) {
		t.Fatalf("want ErrRoomStarted, got %v", err)
	}
}

// StartExpired starts a room that is not full once it is old enough: how the
// creator starts a room whose waiting time is over when no lobby holds its timer.
func TestMemoryStartExpired(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	id, _ := m.CreateWithMax(ctx, "four", 7, 4)
	if _, err := m.StartExpired(ctx, id, 7, time.Hour); !errors.Is(err, ErrRoomNotFull) {
		t.Fatalf("a young room: want ErrRoomNotFull, got %v", err)
	}
	if _, err := m.StartExpired(ctx, id, 7, 0); !errors.Is(err, ErrRoomNotFull) {
		t.Fatalf("no waiting time is Start: want ErrRoomNotFull, got %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := m.StartExpired(ctx, id, 8, 10*time.Millisecond); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("want ErrNotOwner, got %v", err)
	}
	got, err := m.StartExpired(ctx, id, 7, 10*time.Millisecond)
	if err != nil || got.Participants != 1 || got.Max != 4 {
		t.Fatalf("an old room: %+v %v", got, err)
	}
	if _, err := m.StartExpired(ctx, id, 7, 10*time.Millisecond); !errors.Is(err, ErrRoomStarted) {
		t.Fatalf("want ErrRoomStarted, got %v", err)
	}
}
