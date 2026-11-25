package router

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lemigeo/go-socket/internal/pb"
)

type session struct{ log []string }

func (s *session) note(v string) { s.log = append(s.log, v) }

func TestDispatchByMessageID(t *testing.T) {
	r := New[*session]()
	r.Handle(1, func(s *session, m Msg) error { s.note("one:" + string(m.Payload)); return nil })
	r.Handle(2, func(s *session, m Msg) error { s.note("two"); return nil })

	s := &session{}
	for _, id := range []uint16{2, 1, 2} {
		if err := r.Dispatch(s, id, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"two", "one:x", "two"}; !reflect.DeepEqual(s.log, want) {
		t.Fatalf("log = %v, want %v", s.log, want)
	}
	if !r.Has(1) || r.Has(3) {
		t.Fatal("Has is wrong")
	}
	if got := r.IDs(); !reflect.DeepEqual(got, []uint16{1, 2}) {
		t.Fatalf("IDs = %v", got)
	}
}

func TestUnknownMessageAndFallback(t *testing.T) {
	r := New[*session]()
	r.Handle(1, func(*session, Msg) error { return nil })
	if err := r.Dispatch(&session{}, 99, nil); !errors.Is(err, ErrUnknownMessage) {
		t.Fatalf("got %v, want ErrUnknownMessage", err)
	}

	r.Fallback(func(s *session, m Msg) error { s.note("fallback"); return nil })
	s := &session{}
	if err := r.Dispatch(s, 99, nil); err != nil || len(s.log) != 1 {
		t.Fatalf("fallback not used: err=%v log=%v", err, s.log)
	}
	// The fallback does not make unregistered IDs "handled".
	if r.Has(99) {
		t.Fatal("Has(99) should be false")
	}
	// A registered ID still wins over the fallback.
	s = &session{}
	_ = r.Dispatch(s, 1, nil)
	if len(s.log) != 0 {
		t.Fatal("fallback ran for a registered ID")
	}
}

func TestHandlerErrorsAreReturned(t *testing.T) {
	boom := errors.New("boom")
	r := New[*session]()
	r.Handle(1, func(*session, Msg) error { return boom })
	if err := r.Dispatch(&session{}, 1, nil); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestMiddlewareOrder(t *testing.T) {
	trace := func(name string) Middleware[*session] {
		return func(next Handler[*session]) Handler[*session] {
			return func(s *session, m Msg) error {
				s.note(name + ">")
				err := next(s, m)
				s.note("<" + name)
				return err
			}
		}
	}
	r := New[*session]()
	r.Use(trace("a"), trace("b"))
	r.Handle(1, func(s *session, _ Msg) error { s.note("h"); return nil })
	r.Fallback(func(s *session, _ Msg) error { s.note("f"); return nil })

	s := &session{}
	_ = r.Dispatch(s, 1, nil)
	_ = r.Dispatch(s, 2, nil) // the fallback is wrapped too
	if got, want := strings.Join(s.log, " "), "a> b> h <b <a a> b> f <b <a"; got != want {
		t.Fatalf("trace = %q, want %q", got, want)
	}
}

func TestMiddlewareCanShortCircuitByID(t *testing.T) {
	deny := errors.New("denied")
	r := New[*session]()
	r.Use(func(next Handler[*session]) Handler[*session] {
		return func(s *session, m Msg) error {
			if m.ID == 2 {
				return deny
			}
			return next(s, m)
		}
	})
	r.Handle(1, func(*session, Msg) error { return nil })
	r.Handle(2, func(s *session, _ Msg) error { s.note("must not run"); return nil })

	s := &session{}
	if err := r.Dispatch(s, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.Dispatch(s, 2, nil); !errors.Is(err, deny) || len(s.log) != 0 {
		t.Fatalf("err=%v log=%v", err, s.log)
	}
}

func TestMisuseIsRejected(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		fn()
	}
	h := func(*session, Msg) error { return nil }

	r := New[*session]()
	r.Handle(1, h)
	mustPanic("duplicate ID", func() { r.Handle(1, h) })
	mustPanic("Use after Handle", func() { r.Use(func(n Handler[*session]) Handler[*session] { return n }) })
	mustPanic("nil handler", func() { r.Handle(2, nil) })
}

func TestTyped(t *testing.T) {
	r := New[*session]()
	r.Handle(1, Typed(func(s *session, p *pb.ChatReq) error {
		s.note("chat")
		if p.Text == "" {
			return errors.New("empty")
		}
		return nil
	}))

	s := &session{}
	if err := r.Dispatch(s, 1, pb.MustMarshal(&pb.ChatReq{Text: "hi"})); err != nil || len(s.log) != 1 {
		t.Fatalf("valid payload: err=%v log=%v", err, s.log)
	}

	// A payload that does not decode never reaches the handler.
	s = &session{}
	err := r.Dispatch(s, 1, []byte{0x0a, 0x05, 'a'}) // string cut short
	if !errors.Is(err, ErrBadPayload) || len(s.log) != 0 {
		t.Fatalf("bad payload: err=%v log=%v", err, s.log)
	}

	// Handler errors pass through unchanged and are not mistaken for bad payloads.
	err = r.Dispatch(&session{}, 1, nil)
	if err == nil || errors.Is(err, ErrBadPayload) {
		t.Fatalf("handler error: got %v", err)
	}
}

func TestNoPayloadIgnoresBody(t *testing.T) {
	r := New[*session]()
	r.Handle(1, NoPayload(func(s *session) error { s.note("ran"); return nil }))
	s := &session{}
	if err := r.Dispatch(s, 1, []byte("future fields")); err != nil || len(s.log) != 1 {
		t.Fatalf("err=%v log=%v", err, s.log)
	}
}
