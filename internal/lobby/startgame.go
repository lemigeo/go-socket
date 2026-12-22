package lobby

import (
	"context"
	"errors"
	"net"
	"sort"
	"strconv"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

// Starting a game, in the order the checks and side effects happen:
//
//  1. The sender must be in a room, be its creator, and not be starting one
//     already. The database then moves the room to "playing" with one
//     conditional UPDATE (creator and state checked in the statement), so the
//     game starts once even if several lobby servers get the request.
//  2. The member list of the room and the game servers are read from Redis,
//     after every earlier write of this server, so they include the latest joins.
//  3. The game servers that have room left are tried from the one with the
//     fewest rooms; the first one that accepts creates the room and reserves
//     it for the members.
//  4. The members' state in Redis becomes game plus that server's name. Only
//     members that are still in the waiting room are moved.
//  5. Each member gets MOVE_TO_ROOM_NOTI, directly if it is connected to this
//     lobby server, otherwise through the inbox of its lobby server.
//
// When step 2 or 3 fails, the room is opened again and the creator gets an
// error. Everything that waits for I/O runs outside the lobby goroutine and
// continues there as an evResult event.

func (l *Lobby) handleStartGame(s *Session) error {
	switch {
	case !s.inRoom:
		return fail(pb.ErrNotInRoom, "join a room first")
	case !s.owner:
		return fail(pb.ErrNotRoomOwner, "only the creator can start the game")
	case s.busy:
		return fail(pb.ErrGameStarted, "the game is already starting")
	}
	roomID := s.roomID
	var (
		room store.Room
		err  error
	)
	ok := l.submit(func(ctx context.Context) {
		// A room whose waiting time is over starts with whoever is there, even
		// when its timer is gone (the lobby that held it restarted).
		room, err = l.rooms.StartExpired(ctx, roomID, s.UID, l.cfg.RoomWait)
	}, func() {
		switch {
		case errors.Is(err, store.ErrNotOwner):
			l.startFailed(s, roomID, false, pb.ErrNotRoomOwner, "only the creator can start the game")
		case errors.Is(err, store.ErrRoomStarted):
			l.startFailed(s, roomID, false, pb.ErrGameStarted, "the game has already started")
		case errors.Is(err, store.ErrRoomNotFound):
			l.startFailed(s, roomID, false, pb.ErrRoomNotFound, "no such room")
		case errors.Is(err, store.ErrRoomNotFull):
			l.startFailed(s, roomID, false, pb.ErrBadMessage, "the room is not full yet")
		case err != nil:
			l.log.Error("start game failed", "room", roomID, "err", err)
			l.startFailed(s, roomID, false, pb.ErrInternal, "cannot start the game")
		default:
			l.collect(s, room)
		}
	})
	if !ok {
		return fail(pb.ErrServerFull, "server busy, try again")
	}
	s.busy = true
	return nil
}

// autoStart is the end of a room's waiting time (Config.RoomWait): the game
// starts with whoever is in the room, even if it is not full. It does nothing
// when the room has been started, left or closed in the meantime. When it
// cannot try now (the creator has a database request running, the worker's
// queue is full) or the database fails, it tries again after Config.RoomRetry:
// a room that is not full could not be started by hand before the waiting time
// ran out, and must not wait for ever.
func (l *Lobby) autoStart(s *Session, roomID uint64) {
	if s.gone || !s.inRoom || !s.owner || s.roomID != roomID {
		return
	}
	if s.busy {
		l.retryAutoStart(s, roomID)
		return
	}
	var (
		room store.Room
		err  error
	)
	ok := l.submit(func(ctx context.Context) {
		room, err = l.rooms.StartNow(ctx, roomID, s.UID)
	}, func() {
		switch {
		case err == nil:
			l.collect(s, room)
		case errors.Is(err, store.ErrRoomStarted), errors.Is(err, store.ErrRoomNotFound), errors.Is(err, store.ErrNotOwner):
			s.busy = false // started or closed already
		default:
			s.busy = false
			l.log.Error("auto start failed", "room", roomID, "err", err)
			l.retryAutoStart(s, roomID)
		}
	})
	if !ok {
		l.retryAutoStart(s, roomID)
		return
	}
	s.busy = true
	l.log.Debug("room waiting time over: starting the game", "room", roomID)
}

// retryAutoStart runs autoStart again after Config.RoomRetry.
func (l *Lobby) retryAutoStart(s *Session, roomID uint64) {
	d := l.cfg.RoomRetry
	if d <= 0 {
		d = time.Second
	}
	time.AfterFunc(d, func() {
		l.post(event{kind: evResult, run: func() { l.autoStart(s, roomID) }})
	})
}

// startFailed ends a start attempt. reopen puts the room back in the list when
// the database already marked it as playing.
func (l *Lobby) startFailed(s *Session, roomID uint64, reopen bool, code pb.ErrorCode, msg string) {
	s.busy = false
	if reopen {
		l.worker.Submit(func(ctx context.Context) {
			if err := l.rooms.Reopen(ctx, roomID); err != nil {
				l.log.Error("reopening a room failed", "room", roomID, "err", err)
			}
		})
	}
	if !s.gone {
		s.sendError(pb.MsgStartGameReq, code, msg)
	}
}

// locDo runs job on the ordered Redis worker and then fn on the lobby
// goroutine. It returns false if the worker's queue is full.
func (l *Lobby) locDo(job func(ctx context.Context, reg registry.Registry), fn func()) bool {
	return l.loc.Do(func(ctx context.Context, reg registry.Registry) {
		job(ctx, reg)
		l.post(event{kind: evResult, run: fn})
	})
}

// collect is step 2.
func (l *Lobby) collect(s *Session, room store.Room) {
	idStr := strconv.FormatUint(room.ID, 10)
	var (
		members []string
		servers []registry.ServerInfo
		merr    error
		serr    error
	)
	ok := l.locDo(func(ctx context.Context, reg registry.Registry) {
		members, merr = reg.RoomMembers(ctx, idStr)
		servers, serr = reg.ListServers(ctx, registry.TypeGame)
	}, func() {
		if merr != nil || serr != nil {
			l.log.Error("reading the game data failed", "room", room.ID, "members", merr, "servers", serr)
			l.startFailed(s, room.ID, true, pb.ErrInternal, "cannot start the game")
			return
		}
		if len(members) == 0 || len(members) > l.cfg.MaxRoomPlayers {
			l.log.Error("unusable member list", "room", room.ID, "members", len(members))
			l.startFailed(s, room.ID, true, pb.ErrInternal, "cannot start the game")
			return
		}
		cands := pickGameServers(servers, l.cfg.Game)
		if len(cands) == 0 {
			l.startFailed(s, room.ID, true, pb.ErrNoGameServer, "no game server available")
			return
		}
		l.create(s, room, members, cands)
	})
	if !ok {
		l.startFailed(s, room.ID, true, pb.ErrServerFull, "server busy, try again")
	}
}

// pickGameServers returns the servers that can host another room of the game,
// the one with the fewest rooms first (ties by name, so the order is stable).
// An empty game accepts every server.
func pickGameServers(servers []registry.ServerInfo, game string) []registry.ServerInfo {
	out := make([]registry.ServerInfo, 0, len(servers))
	for _, sv := range servers {
		if sv.IP == "" || sv.Port <= 0 || sv.Rooms >= sv.MaxRooms {
			continue
		}
		if game != "" && sv.Game != game {
			continue
		}
		out = append(out, sv)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Rooms != out[j].Rooms {
			return out[i].Rooms < out[j].Rooms
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// create is step 3: it asks the candidates one by one, off the lobby goroutine.
func (l *Lobby) create(s *Session, room store.Room, members []string, cands []registry.ServerInfo) {
	select {
	case l.slots <- struct{}{}:
	default:
		l.startFailed(s, room.ID, true, pb.ErrServerFull, "server busy, try again")
		return
	}
	req := link.CreateRoom{
		RoomID:     strconv.FormatUint(room.ID, 10),
		RoomName:   room.Name,
		Owner:      s.PlayerID,
		MaxPlayers: uint16(l.capacity(room.Max)),
		Attendees:  members,
	}
	go func() {
		defer func() { <-l.slots }()
		var chosen *registry.ServerInfo
		for i := range cands {
			addr := net.JoinHostPort(cands[i].IP, strconv.Itoa(cands[i].Port))
			req.Game = cands[i].Game // the game of the lobby, or whatever the server runs
			status, err := link.RequestCreateRoom(l.ctx, addr, req, l.cfg.GameTimeout)
			if err == nil && status == link.CreateOK {
				chosen = &cands[i]
				break
			}
			l.log.Warn("game server did not create the room", "server", cands[i].Name, "status", status, "err", err)
		}
		l.post(event{kind: evResult, run: func() {
			if chosen == nil {
				l.startFailed(s, room.ID, true, pb.ErrNoGameServer, "no game server available")
				return
			}
			l.move(s, room, req.Attendees, *chosen)
		}})
	}()
}

// movedPlayer is a member that was switched to the game server.
type movedPlayer struct{ player, lobby string }

// move is step 4: the members that are still waiting get the game server as their place.
func (l *Lobby) move(s *Session, room store.Room, attendees []string, game registry.ServerInfo) {
	idStr := strconv.FormatUint(room.ID, 10)
	var moved []movedPlayer
	ok := l.locDo(func(ctx context.Context, reg registry.Registry) {
		current, err := reg.RoomMembers(ctx, idStr)
		if err != nil {
			l.log.Error("reading the members failed", "room", room.ID, "err", err)
			return
		}
		still := make(map[string]struct{}, len(current))
		for _, p := range current {
			still[p] = struct{}{}
		}
		for _, p := range attendees {
			if _, in := still[p]; !in {
				continue // left the waiting room meanwhile
			}
			loc, known, err := reg.GetUserLocation(ctx, p)
			if err != nil || !known {
				continue // disconnected: do not bring its record back
			}
			if err := reg.SetUserGame(ctx, p, game.Name, strconv.FormatUint(room.ID, 10)); err != nil {
				l.log.Error("moving a player failed", "player", p, "err", err)
				continue
			}
			moved = append(moved, movedPlayer{p, loc.Lobby})
		}
	}, func() {
		s.busy = false
		l.notify(room, moved)
		l.log.Info("game started", "room", room.ID, "game_server", game.Name, "players", len(moved))
	})
	if !ok {
		l.startFailed(s, room.ID, true, pb.ErrServerFull, "server busy, try again")
	}
}

// notify is step 5.
func (l *Lobby) notify(room store.Room, moved []movedPlayer) {
	idStr := strconv.FormatUint(room.ID, 10)
	for _, m := range moved {
		n := registry.Notice{
			Player: m.player, RoomID: idStr, RoomName: room.Name,
			Players: len(moved), Max: l.capacity(room.Max),
		}
		if sess := l.byPlayer[m.player]; sess != nil {
			l.deliver(sess, n)
		} else if m.lobby != "" && m.lobby != l.cfg.Name {
			l.loc.PushNotice(m.lobby, n)
		}
	}
}

// onNotice handles a notice another lobby server left in this one's inbox.
func (l *Lobby) onNotice(n registry.Notice) {
	if sess := l.byPlayer[n.Player]; sess != nil {
		l.deliver(sess, n)
	}
}

// deliver sends the notice to a player, but only when the player is in that
// room: MOVE_TO_ROOM_NOTI (game started), ROOM_UPDATE_NOTI (somebody came or
// went) or ROOM_CLOSED_NOTI (the creator left, so the player is out too).
func (l *Lobby) deliver(s *Session, n registry.Notice) {
	if !s.inRoom || strconv.FormatUint(s.roomID, 10) != n.RoomID {
		return
	}
	info := &pb.RoomInfo{Id: n.RoomID, Name: n.RoomName, Players: int32(n.Players), MaxPlayers: int32(n.Max), RemainingMs: n.Remaining}
	switch n.Kind {
	case registry.NoticeUpdate:
		s.Send(pb.MsgRoomUpdateNoti, info)
	case registry.NoticeClosed:
		s.inRoom, s.owner = false, false
		s.Send(pb.MsgRoomClosedNoti, info)
	default:
		s.Send(pb.MsgMoveToRoomNoti, info)
	}
}
