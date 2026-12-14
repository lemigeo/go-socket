package gamehost

import (
	"log/slog"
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

// Session is one connected player as seen by the game server.
//
// The room field is owned by the hub goroutine. Everything else is
// immutable after creation, so a *Session can be handed to room goroutines.
type Session struct {
	key      sessionKey
	PlayerID string
	room     *roomHandle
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

// Sanitize trims s, drops control characters and truncates it to max runes.
func Sanitize(s string, max int) string {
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
