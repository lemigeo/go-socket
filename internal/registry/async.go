package registry

import (
	"context"
	"io"
	"log/slog"
	"time"
)

const opTimeout = 3 * time.Second

// Async applies user-location updates to a Registry on its own goroutine, in
// the order they were queued, so a server's message loop never waits for
// Redis. When the queue is full an update is dropped and logged: locations
// are best-effort data.
type Async struct {
	reg  Registry
	log  *slog.Logger
	jobs chan func(ctx context.Context)
}

func NewAsync(reg Registry, queue int, log *slog.Logger) *Async {
	if queue <= 0 {
		queue = 4096
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Async{reg: reg, log: log, jobs: make(chan func(ctx context.Context), queue)}
}

// SetUserLocation queues an update.
func (a *Async) SetUserLocation(userID, serverType, serverName string) {
	a.submit("set user location", func(ctx context.Context) error {
		return a.reg.SetUserLocation(ctx, userID, serverType, serverName)
	})
}

// EnterLobby queues recording a login to a lobby server (see Registry.EnterLobby).
func (a *Async) EnterLobby(userID, lobbyName string) {
	a.submit("enter lobby", func(ctx context.Context) error { return a.reg.EnterLobby(ctx, userID, lobbyName) })
}

// RemoveUser queues the removal of a user.
func (a *Async) RemoveUser(userID string) {
	a.submit("remove user", func(ctx context.Context) error { return a.reg.RemoveUser(ctx, userID) })
}

// ReturnToLobby queues sending a user back to the lobby server they came from.
func (a *Async) ReturnToLobby(userID string) {
	a.submit("return to lobby", func(ctx context.Context) error { return a.reg.ReturnToLobby(ctx, userID) })
}

// SetServerRooms queues an update of a server's room count.
func (a *Async) SetServerRooms(serverType, name string, rooms int) {
	a.submit("set server rooms", func(ctx context.Context) error {
		return a.reg.SetServerRooms(ctx, serverType, name, rooms)
	})
}

// AddRoomMember queues adding a player to a lobby room's member list.
func (a *Async) AddRoomMember(roomID, playerID string) {
	a.submit("add room member", func(ctx context.Context) error { return a.reg.AddRoomMember(ctx, roomID, playerID) })
}

// RemoveRoomMember queues removing a player from a lobby room's member list.
func (a *Async) RemoveRoomMember(roomID, playerID string) {
	a.submit("remove room member", func(ctx context.Context) error { return a.reg.RemoveRoomMember(ctx, roomID, playerID) })
}

// PushNotice queues a notice for another lobby server.
func (a *Async) PushNotice(lobbyName string, n Notice) {
	a.submit("push notice", func(ctx context.Context) error { return a.reg.PushNotice(ctx, lobbyName, n) })
}

// Do queues job to run on the worker after everything queued before it, with
// the registry, so a read sees the writes that precede it. It returns false,
// without running job, when the queue is full. The job must stay short.
func (a *Async) Do(job func(ctx context.Context, reg Registry)) bool {
	select {
	case a.jobs <- func(ctx context.Context) { job(ctx, a.reg) }:
		return true
	default:
		a.log.Warn("registry queue full, rejecting job")
		return false
	}
}

func (a *Async) submit(what string, f func(ctx context.Context) error) {
	job := func(ctx context.Context) {
		if err := f(ctx); err != nil {
			a.log.Warn("registry write failed", "op", what, "err", err)
		}
	}
	select {
	case a.jobs <- job:
	default:
		a.log.Warn("registry queue full, dropping write", "op", what)
	}
}

// Run applies queued writes until ctx is cancelled, then flushes what is
// still queued and returns.
func (a *Async) Run(ctx context.Context) {
	for {
		select {
		case job := <-a.jobs:
			a.run(job)
		case <-ctx.Done():
			for {
				select {
				case job := <-a.jobs:
					a.run(job)
				default:
					return
				}
			}
		}
	}
}

func (a *Async) run(job func(ctx context.Context)) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	job(ctx)
}
