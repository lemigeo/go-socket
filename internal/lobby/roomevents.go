package lobby

import (
	"context"
	"errors"
	"strconv"

	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
	"github.com/lemigeo/go-socket/internal/store"
)

// Waiting-room events.
//
//   - Somebody enters or leaves: every player in the room gets
//     ROOM_UPDATE_NOTI (body RoomInfo with the new player count).
//   - The creator leaves: the room goes inactive in the database, the creator
//     gets LEFT_RES and every other player gets ROOM_CLOSED_NOTI and is out of
//     the room.
//   - Once the room's game has started (status 2), LEAVE_ROOM_REQ to the lobby
//     is ignored: no reply, nothing changes.
//
// The members can be connected to different lobby servers. The member list and
// each member's lobby server are read from Redis; a member on this server is
// served directly and every other one through that server's notice inbox.

// handleLeaveData: the client leaves the waiting room (or a game it has been
// called to but has not entered). The database decides whether the room is
// still waiting, so the rule holds whichever lobby server gets the request.
func (l *Lobby) handleLeaveData(s *Session) error {
	if !s.inRoom {
		return fail(pb.ErrNotInRoom, "not in a room")
	}
	if s.busy {
		return nil // a request of this session is still running
	}
	l.exitRoom(s, true)
	return nil
}

// exitRoom takes s out of its waiting room. explicit is a LEAVE_ROOM_REQ (it
// is answered); otherwise the player disconnected.
func (l *Lobby) exitRoom(s *Session, explicit bool) {
	id, owner, player := s.roomID, s.owner, s.PlayerID
	idStr := strconv.FormatUint(id, 10)
	var (
		room store.Room
		err  error
	)
	ok := l.submit(func(ctx context.Context) {
		if owner {
			err = l.rooms.Disband(ctx, id)
		} else {
			room, err = l.rooms.LeaveWaiting(ctx, id)
		}
	}, func() {
		s.busy, s.exiting = false, false
		switch {
		case errors.Is(err, store.ErrRoomStarted):
			// Playing: the leave is ignored. A disconnected player still
			// gives its seat back.
			if s.gone {
				l.leaveRoom(s)
			}
			return
		case err != nil && !errors.Is(err, store.ErrRoomNotFound):
			l.log.Error("leaving the room failed", "room", id, "err", err)
			if s.gone {
				l.leaveRoom(s)
			} else if explicit {
				s.sendError(pb.MsgLeaveRoomReq, pb.ErrInternal, "cannot leave the room")
			}
			return
		}
		// Out of the room (ErrRoomNotFound: it was gone already).
		s.inRoom, s.owner = false, false
		l.loc.RemoveRoomMember(idStr, player)
		if explicit && !s.gone {
			s.Send(pb.MsgLeftRes, nil)
			l.loc.SetUserLocation(player, registry.TypeLobby, l.cfg.Name)
		}
		switch {
		case err != nil:
		case owner:
			l.announce(registry.NoticeClosed, id, "", 0, 0, 0)
		default:
			l.announce(registry.NoticeUpdate, id, room.Name, int(room.Participants), l.capacity(room.Max), l.remaining(room.Age))
		}
	})
	if !ok {
		if s.gone {
			l.leaveRoom(s)
		} else if explicit {
			s.sendError(pb.MsgLeaveRoomReq, pb.ErrServerFull, "server busy, try again")
		}
		return
	}
	s.busy, s.exiting = true, true
}

// announce tells the members of room id (as Redis lists them now) about a
// change. For NoticeClosed the member list is emptied as well.
func (l *Lobby) announce(kind string, id uint64, name string, players, max int, remaining int64) {
	idStr := strconv.FormatUint(id, 10)
	type target struct{ player, lobby string }
	var targets []target
	ok := l.locDo(func(ctx context.Context, reg registry.Registry) {
		members, err := reg.RoomMembers(ctx, idStr)
		if err != nil {
			l.log.Error("reading the members failed", "room", id, "err", err)
			return
		}
		for _, p := range members {
			if kind == registry.NoticeClosed {
				_ = reg.RemoveRoomMember(ctx, idStr, p)
			}
			loc, known, err := reg.GetUserLocation(ctx, p)
			if err != nil || !known {
				continue // disconnected
			}
			targets = append(targets, target{p, loc.Lobby})
		}
	}, func() {
		for _, t := range targets {
			n := registry.Notice{
				Kind: kind, Player: t.player, RoomID: idStr, RoomName: name,
				Players: players, Max: max, Remaining: remaining,
			}
			if sess := l.byPlayer[t.player]; sess != nil {
				l.deliver(sess, n)
			} else if t.lobby != "" && t.lobby != l.cfg.Name {
				l.loc.PushNotice(t.lobby, n)
			}
		}
	})
	if !ok {
		l.log.Error("redis queue full, room members not told", "room", id, "kind", kind)
	}
}
