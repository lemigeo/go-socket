// Package store holds the room list shared by all lobby servers.
//
// Several lobby servers can run at once, so the database is the source of
// truth: they must not keep their own copy of the room list. Everything that
// has to be consistent across instances (a seat being taken, a room becoming
// empty) is a single atomic statement. Package store has no dependency on a
// SQL driver: the program that opens a MySQL store imports
// github.com/go-sql-driver/mysql itself.
package store

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// Room status values, as stored in the status column.
const (
	StatusInactive uint8 = 0
	StatusActive   uint8 = 1
	// StatusPlaying: the creator started the game. The room no longer shows
	// in the list and takes no more players; it goes inactive when its last
	// participant leaves, like an active one.
	StatusPlaying uint8 = 2
)

var (
	// ErrRoomNotFound: no active room has that ID.
	ErrRoomNotFound = errors.New("store: room not found")
	// ErrRoomFull: the room has no free seat.
	ErrRoomFull = errors.New("store: room is full")
	// ErrRoomStarted: the room's game has already started.
	ErrRoomStarted = errors.New("store: game already started")
	// ErrNotOwner: only the player who created the room may start its game.
	ErrNotOwner = errors.New("store: not the room's creator")
	// ErrRoomNotFull: a room created with its own capacity starts only when
	// every seat is taken.
	ErrRoomNotFull = errors.New("store: room is not full")
)

// Room is one active room.
type Room struct {
	ID           uint64
	Name         string
	Participants uint32
	// Max is the room's own capacity, chosen by its creator. 0 means the room
	// has none: it takes the lobby's capacity and starts with any number of
	// players.
	Max uint32
	// Age is the time since the room was created (whole seconds for MySQL). Only
	// Join and LeaveWaiting fill it.
	Age time.Duration
}

// Capacity is the number of seats of a room: its own Max, but never more than
// the lobby's capacity. roomMax 0 means the lobby's capacity.
func Capacity(roomMax, lobbyMax uint32) uint32 {
	if roomMax > 0 && roomMax < lobbyMax {
		return roomMax
	}
	return lobbyMax
}

// Rooms is the storage behind the lobby. Every method is safe to call from
// several lobby servers at the same time.
type Rooms interface {
	// Create inserts an active room that already holds its creator
	// (participants = 1) and returns its ID.
	Create(ctx context.Context, name string, uid uint64) (id uint64, err error)
	// CreateWithMax is Create for a room with its own capacity max (see
	// Room.Max). The room's game can only be started when all max seats are
	// taken (Start returns ErrRoomNotFull before that).
	CreateWithMax(ctx context.Context, name string, uid uint64, max uint32) (id uint64, err error)
	// Join takes a seat in an active room that has fewer than max
	// participants. It returns ErrRoomNotFound for an unknown or inactive
	// room and ErrRoomFull when no seat is free.
	Join(ctx context.Context, id uint64, max uint32) (Room, error)
	// Start moves an active room to StatusPlaying, once, and only for the
	// player that created it (uid). It returns ErrRoomNotFound for an unknown
	// or inactive room, ErrNotOwner when uid did not create it and
	// ErrRoomStarted when the game was started before.
	Start(ctx context.Context, id, uid uint64) (Room, error)
	// StartNow is Start without the check that every seat is taken: the lobby
	// calls it when the room's waiting time is over, with whoever is there.
	StartNow(ctx context.Context, id, uid uint64) (Room, error)
	// StartExpired is Start, except that a room that is not full still starts
	// once it is at least wait old. It is how the creator starts a room whose
	// waiting time is over when no lobby server holds that room's timer any
	// more (the lobby that made it restarted). A wait of 0 or less is Start.
	StartExpired(ctx context.Context, id, uid uint64, wait time.Duration) (Room, error)
	// Reopen undoes Start (the game could not be launched) and does nothing
	// for a room that is not playing.
	Reopen(ctx context.Context, id uint64) error
	// Leave gives a seat back. The room becomes inactive (status 0) when its
	// last participant leaves. Leaving an unknown room is not an error.
	Leave(ctx context.Context, id uint64) error
	// LeaveWaiting gives a seat back like Leave, but only while the room is
	// waiting (StatusActive), and returns the room as it is afterwards. It
	// returns ErrRoomStarted for a playing room (nothing changes) and
	// ErrRoomNotFound for an unknown or inactive one.
	LeaveWaiting(ctx context.Context, id uint64) (Room, error)
	// Disband closes a waiting room for everybody: status 0, no participants.
	// It returns ErrRoomStarted for a playing room (nothing changes) and
	// ErrRoomNotFound for an unknown or inactive one.
	Disband(ctx context.Context, id uint64) error
	// Finish closes a room whatever its state: status 0, no participants. The
	// game server calls it when the room of a game is over. Closing a room
	// that is closed already (or unknown) is not an error.
	Finish(ctx context.Context, id uint64) error
	// ListActive returns up to limit active rooms, oldest first.
	ListActive(ctx context.Context, limit int) ([]Room, error)
	Close() error
}

// Memory is a Rooms store that keeps everything in process memory. Lobby
// servers that share one Memory behave like lobby servers sharing a database,
// which is how the tests cover several instances. Without a database the
// lobby uses it too, but then the rooms are lost on exit.
type Memory struct {
	mu     sync.Mutex
	nextID uint64
	rooms  map[uint64]MemoryRoom
}

// MemoryRoom is a row of the Memory store.
type MemoryRoom struct {
	Name         string
	UID          uint64
	Participants uint32
	Status       uint8
	Max          uint32
	CreatedAt    time.Time
}

func NewMemory() *Memory { return &Memory{rooms: make(map[uint64]MemoryRoom)} }

func (m *Memory) Create(ctx context.Context, name string, uid uint64) (uint64, error) {
	return m.CreateWithMax(ctx, name, uid, 0)
}

func (m *Memory) CreateWithMax(_ context.Context, name string, uid uint64, max uint32) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	m.rooms[m.nextID] = MemoryRoom{Name: name, UID: uid, Participants: 1, Status: StatusActive, Max: max, CreatedAt: time.Now()}
	return m.nextID, nil
}

func (m *Memory) Join(_ context.Context, id uint64, max uint32) (Room, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rooms[id]
	if !ok || r.Status == StatusInactive {
		return Room{}, ErrRoomNotFound
	}
	if r.Status == StatusPlaying {
		return Room{}, ErrRoomStarted
	}
	if r.Participants >= Capacity(r.Max, max) {
		return Room{}, ErrRoomFull
	}
	r.Participants++
	m.rooms[id] = r
	return Room{ID: id, Name: r.Name, Participants: r.Participants, Max: r.Max, Age: time.Since(r.CreatedAt)}, nil
}

func (m *Memory) Start(_ context.Context, id, uid uint64) (Room, error) {
	return m.start(id, uid, false, 0)
}

func (m *Memory) StartNow(_ context.Context, id, uid uint64) (Room, error) {
	return m.start(id, uid, true, 0)
}

func (m *Memory) StartExpired(_ context.Context, id, uid uint64, wait time.Duration) (Room, error) {
	return m.start(id, uid, false, wait)
}

// start moves a room to playing. A room with its own capacity must be full
// unless force is set or the room is at least expiry old (expiry > 0).
func (m *Memory) start(id, uid uint64, force bool, expiry time.Duration) (Room, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rooms[id]
	switch {
	case !ok || r.Status == StatusInactive:
		return Room{}, ErrRoomNotFound
	case r.UID != uid:
		return Room{}, ErrNotOwner
	case r.Status == StatusPlaying:
		return Room{}, ErrRoomStarted
	case !force && r.Max > 0 && r.Participants < r.Max && !(expiry > 0 && time.Since(r.CreatedAt) >= expiry):
		return Room{}, ErrRoomNotFull
	}
	r.Status = StatusPlaying
	m.rooms[id] = r
	return Room{ID: id, Name: r.Name, Participants: r.Participants, Max: r.Max}, nil
}

func (m *Memory) Reopen(_ context.Context, id uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rooms[id]; ok && r.Status == StatusPlaying {
		r.Status = StatusActive
		m.rooms[id] = r
	}
	return nil
}

func (m *Memory) Leave(_ context.Context, id uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rooms[id]; ok {
		if r.Participants <= 1 {
			r.Status = StatusInactive
		}
		if r.Participants > 0 {
			r.Participants--
		}
		m.rooms[id] = r
	}
	return nil
}

func (m *Memory) LeaveWaiting(_ context.Context, id uint64) (Room, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rooms[id]
	switch {
	case !ok || r.Status == StatusInactive:
		return Room{}, ErrRoomNotFound
	case r.Status == StatusPlaying:
		return Room{}, ErrRoomStarted
	}
	if r.Participants <= 1 {
		r.Status = StatusInactive
	}
	if r.Participants > 0 {
		r.Participants--
	}
	m.rooms[id] = r
	return Room{ID: id, Name: r.Name, Participants: r.Participants, Max: r.Max, Age: time.Since(r.CreatedAt)}, nil
}

func (m *Memory) Disband(_ context.Context, id uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rooms[id]
	switch {
	case !ok || r.Status == StatusInactive:
		return ErrRoomNotFound
	case r.Status == StatusPlaying:
		return ErrRoomStarted
	}
	r.Status, r.Participants = StatusInactive, 0
	m.rooms[id] = r
	return nil
}

func (m *Memory) Finish(_ context.Context, id uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rooms[id]; ok && r.Status != StatusInactive {
		r.Status, r.Participants = StatusInactive, 0
		m.rooms[id] = r
	}
	return nil
}

func (m *Memory) ListActive(_ context.Context, limit int) ([]Room, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Room
	for id, r := range m.rooms {
		if r.Status == StatusActive {
			out = append(out, Room{ID: id, Name: r.Name, Participants: r.Participants, Max: r.Max})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) Close() error { return nil }

// Snapshot returns a copy of the stored rows, inactive ones included, for tests.
func (m *Memory) Snapshot() map[uint64]MemoryRoom {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[uint64]MemoryRoom, len(m.rooms))
	for id, r := range m.rooms {
		out[id] = r
	}
	return out
}
