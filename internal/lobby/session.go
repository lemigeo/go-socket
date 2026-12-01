package lobby

import (
	"log/slog"
	"strconv"
	"strings"
	"unicode"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
)

// sessionKey identifies a client session. Session IDs are only unique per
// gateway, so the link is part of the key.
type sessionKey struct {
	link *link.Link
	id   uint64
}

// Session is one logged-in player waiting in (or moving through) the lobby.
// It is owned by the lobby goroutine; the database jobs it starts only read
// the immutable PlayerID and UID.
type Session struct {
	key      sessionKey
	PlayerID string
	// UID is the player ID as a number, which is what the room table stores.
	// Player IDs that are not decimal numbers get 0.
	UID uint64

	inRoom  bool   // a seat is booked in the waiting room roomID
	owner   bool   // the player created that room, so only they may start its game
	roomID  uint64 // valid while inRoom
	busy    bool   // a database request for this session is running
	exiting bool   // that request is a leave of the waiting room
	gone    bool   // disconnected; late results for it are discarded
}

func newSession(key sessionKey, playerID string) *Session {
	uid, _ := strconv.ParseUint(playerID, 10, 64)
	return &Session{key: key, PlayerID: playerID, UID: uid}
}

// SendRaw queues an already-encoded message for the client. It never blocks;
// false means the message was dropped (the link is gone or too slow).
func (s *Session) SendRaw(id uint16, payload []byte) bool {
	return s.key.link.Send(link.Frame{Kind: link.KindData, Session: s.key.id, MsgID: id, Payload: payload})
}

// Send encodes and queues a message.
func (s *Session) Send(id uint16, m pb.Message) bool {
	var payload []byte
	if m != nil {
		var err error
		if payload, err = pb.Marshal(m); err != nil {
			slog.Error("cannot encode message", "msg", pb.MsgName(id), "player", s.PlayerID, "err", err)
			return false
		}
	}
	return s.SendRaw(id, payload)
}

// sendError reports a failed request. request_id is the ID of the message
// that failed, so the client can tell which request an error belongs to.
func (s *Session) sendError(reqID uint16, code pb.ErrorCode, message string) {
	s.Send(pb.MsgErrorRes, &pb.ErrorRes{Code: code, Message: message, RequestId: uint32(reqID)})
}

// Kick asks the gateway to close the client's connection.
func (s *Session) Kick() {
	s.key.link.Send(link.Frame{Kind: link.KindDisconnect, Session: s.key.id})
}

// sanitize trims s, drops control characters and truncates it to max runes.
func sanitize(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return s
}
