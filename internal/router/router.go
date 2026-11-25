// Package router dispatches incoming messages to handlers by message ID.
//
// A Router is generic over the session type S its handlers act on, so the
// gateway (S = its client connection) and the game server (S = a player
// session) share the same mechanism:
//
//	r := router.New[*Session]()
//	r.Use(logging)                                              // middleware
//	r.Handle(pb.MsgJoinRoomReq, router.Typed(l.handleJoinRoom)) // decoded
//	r.Handle(pb.MsgListRoomsReq, router.NoPayload(l.handleList))
//	r.Fallback(forwardToBackend)                                // anything else
//
//	err := r.Dispatch(session, id, payload)
//
// Register everything before the first Dispatch: the handler table is then
// read-only, so Dispatch is safe for concurrent use without locks.
package router

import (
	"errors"
	"fmt"
	"sort"

	"google.golang.org/protobuf/proto"
)

var (
	// ErrUnknownMessage is returned by Dispatch when no handler (and no
	// fallback) is registered for a message ID.
	ErrUnknownMessage = errors.New("router: unknown message")
	// ErrBadPayload is returned by Typed handlers when the payload does not
	// decode. It wraps the decoder's error.
	ErrBadPayload = errors.New("router: malformed payload")
)

// Msg is one inbound message.
type Msg struct {
	ID      uint16
	Payload []byte // protobuf body; owned by the handler
}

// Handler processes a message for session s. A non-nil error is reported to
// the caller of Dispatch, which decides how to answer the client.
type Handler[S any] func(s S, m Msg) error

// Middleware wraps a handler, for cross-cutting concerns such as logging or
// requiring a login. It sees the message ID in m, so it can treat IDs
// differently.
type Middleware[S any] func(next Handler[S]) Handler[S]

// Router maps message IDs to handlers.
type Router[S any] struct {
	handlers map[uint16]Handler[S]
	fallback Handler[S]
	mws      []Middleware[S]
	frozen   bool // set by the first registration; Use is rejected afterwards
}

func New[S any]() *Router[S] {
	return &Router[S]{handlers: make(map[uint16]Handler[S])}
}

// Use adds middleware. The first one added is the outermost. It applies to
// every handler and the fallback, and must be called before any Handle or
// Fallback; misuse panics because it is a start-up programming error.
func (r *Router[S]) Use(mw ...Middleware[S]) {
	if r.frozen {
		panic("router: Use must be called before Handle/Fallback")
	}
	r.mws = append(r.mws, mw...)
}

// Handle registers h for message id. Registering an ID twice panics.
func (r *Router[S]) Handle(id uint16, h Handler[S]) {
	if h == nil {
		panic("router: nil handler")
	}
	if _, dup := r.handlers[id]; dup {
		panic(fmt.Sprintf("router: duplicate handler for message %d", id))
	}
	r.frozen = true
	r.handlers[id] = r.wrap(h)
}

// Fallback registers the handler for IDs that have no handler of their own,
// for example to forward them elsewhere.
func (r *Router[S]) Fallback(h Handler[S]) {
	r.frozen = true
	r.fallback = r.wrap(h)
}

func (r *Router[S]) wrap(h Handler[S]) Handler[S] {
	for i := len(r.mws) - 1; i >= 0; i-- {
		h = r.mws[i](h)
	}
	return h
}

// Has reports whether id has its own handler (the fallback does not count).
func (r *Router[S]) Has(id uint16) bool {
	_, ok := r.handlers[id]
	return ok
}

// IDs returns the registered message IDs in ascending order.
func (r *Router[S]) IDs() []uint16 {
	ids := make([]uint16, 0, len(r.handlers))
	for id := range r.handlers {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// Dispatch runs the handler registered for id, or the fallback, or returns
// ErrUnknownMessage.
func (r *Router[S]) Dispatch(s S, id uint16, payload []byte) error {
	h, ok := r.handlers[id]
	if !ok {
		if r.fallback == nil {
			return ErrUnknownMessage
		}
		h = r.fallback
	}
	return h(s, Msg{ID: id, Payload: payload})
}

// message constrains *T to a generated protobuf message type.
type message[T any] interface {
	*T
	proto.Message
}

// Typed adapts a handler that wants a decoded message. A payload that does
// not decode becomes an error wrapping ErrBadPayload before fn is called.
func Typed[S any, T any, PT message[T]](fn func(s S, req *T) error) Handler[S] {
	return func(s S, m Msg) error {
		req := new(T)
		if err := proto.Unmarshal(m.Payload, PT(req)); err != nil {
			return fmt.Errorf("%w: %v", ErrBadPayload, err)
		}
		return fn(s, req)
	}
}

// NoPayload adapts a handler for messages that carry no body. Any payload
// that is sent anyway is ignored, so the message can gain fields later.
func NoPayload[S any](fn func(s S) error) Handler[S] {
	return func(s S, _ Msg) error { return fn(s) }
}
