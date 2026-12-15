package gamehost

import (
	"errors"
	"log/slog"

	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/router"
)

// appError is a handler error that is meant for the client: it carries the
// error code and a message that is safe to show.
type appError struct {
	code pb.ErrorCode
	msg  string
}

func (e *appError) Error() string { return e.code.String() + ": " + e.msg }

// Fail makes an error that is shown to the client as an ERROR_RES with this
// code and message. Game logic returns it from OnMessage for a request that
// is not allowed; the message must be safe to show.
func Fail(code pb.ErrorCode, msg string) error { return &appError{code: code, msg: msg} }

// replyError turns a handler error into an ErrorRes for the client. Only
// appError text reaches the client; anything unexpected is logged and
// reported as a generic internal error so internals never leak.
func replyError(log *slog.Logger, s *Session, id uint16, err error) {
	var ae *appError
	switch {
	case errors.As(err, &ae):
		s.sendError(id, ae.code, ae.msg)
	case errors.Is(err, router.ErrBadPayload):
		s.sendError(id, pb.ErrBadMessage, "malformed payload")
	case errors.Is(err, router.ErrUnknownMessage):
		s.sendError(id, pb.ErrUnknownMessage, "unknown message id "+pb.MsgName(id))
	default:
		log.Error("handler failed", "msg", pb.MsgName(id), "player", s.PlayerID, "err", err)
		s.sendError(id, pb.ErrInternal, "internal error")
	}
}
