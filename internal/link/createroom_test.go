package link

import (
	"context"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCreateRoomRoundTrip(t *testing.T) {
	for _, in := range []CreateRoom{
		{RoomID: "7", RoomName: "arena", Game: "sanctum", Owner: "alice", MaxPlayers: 4, Attendees: []string{"alice", "bob"}},
		{RoomID: "1", RoomName: "한글 방 🎮", MaxPlayers: 8, Attendees: []string{"플레이어-1"}},
		{RoomID: "2", Attendees: []string{}},
	} {
		got, err := ParseCreateRoom(in.Marshal())
		if err != nil || !reflect.DeepEqual(got, in) {
			t.Fatalf("round trip of %+v: %+v, %v", in, got, err)
		}
	}
}

func TestParseCreateRoomRejectsMalformedInput(t *testing.T) {
	good := CreateRoom{RoomID: "7", RoomName: "arena", Game: "sandbox", MaxPlayers: 4, Attendees: []string{"alice", "bob"}}.Marshal()
	for name, b := range map[string][]byte{
		"empty":         nil,
		"trailing byte": append(append([]byte{}, good...), 0),
		"cut anywhere":  good[:len(good)-1],
		"cut in header": good[:3],
		"count too big": {0, 0, 0, 0, 0, 0, 0, 0, 0, 4, 0xFF, 0xFF}, // claims 65535 attendees
	} {
		if _, err := ParseCreateRoom(b); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// Every prefix of a valid payload is refused.
	for n := 0; n < len(good); n++ {
		if _, err := ParseCreateRoom(good[:n]); err == nil {
			t.Fatalf("a %d byte prefix was accepted", n)
		}
	}
}

func TestMarshalCutsOversizedStringsAndLists(t *testing.T) {
	c := CreateRoom{RoomID: strings.Repeat("a", 70000), Attendees: make([]string, 2000)}
	got, err := ParseCreateRoom(c.Marshal())
	if err != nil || len(got.RoomID) != 0xFFFF || len(got.Attendees) != maxAttendees {
		t.Fatalf("len(room)=%d attendees=%d err=%v", len(got.RoomID), len(got.Attendees), err)
	}
}

// fakeGame answers one connection with reply (called with the request frame).
func fakeGame(t *testing.T, reply func(net.Conn, Frame)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		f, err := ReadFrame(conn)
		if err != nil {
			return
		}
		reply(conn, f)
	}()
	return ln.Addr().String()
}

func TestRequestCreateRoom(t *testing.T) {
	req := CreateRoom{RoomID: "9", RoomName: "x", MaxPlayers: 2, Attendees: []string{"a", "b"}}
	for _, status := range []byte{CreateOK, CreateFull, CreateBad, CreateConflict} {
		addr := fakeGame(t, func(c net.Conn, f Frame) {
			got, err := ParseCreateRoom(f.Payload)
			if f.Kind != KindCreateRoom || err != nil || !reflect.DeepEqual(got, req) {
				t.Errorf("the game server received %+v %v", f, err)
			}
			_ = WriteFrame(c, Frame{Kind: KindCreateRoomRes, Session: f.Session, Payload: []byte{status}})
		})
		got, err := RequestCreateRoom(context.Background(), addr, req, time.Second)
		if err != nil || got != status {
			t.Fatalf("status %d: got %d, %v", status, got, err)
		}
	}
}

func TestRequestCreateRoomFailures(t *testing.T) {
	req := CreateRoom{RoomID: "9", Attendees: []string{"a"}}
	cases := map[string]func(net.Conn, Frame){
		"closes without answering": func(net.Conn, Frame) {},
		"wrong kind": func(c net.Conn, f Frame) {
			_ = WriteFrame(c, Frame{Kind: KindData, Session: f.Session, Payload: []byte{0}})
		},
		"wrong request id": func(c net.Conn, f Frame) {
			_ = WriteFrame(c, Frame{Kind: KindCreateRoomRes, Session: f.Session + 1, Payload: []byte{0}})
		},
		"empty status": func(c net.Conn, f Frame) {
			_ = WriteFrame(c, Frame{Kind: KindCreateRoomRes, Session: f.Session})
		},
	}
	for name, reply := range cases {
		addr := fakeGame(t, reply)
		if st, err := RequestCreateRoom(context.Background(), addr, req, time.Second); err == nil {
			t.Errorf("%s: no error (status %d)", name, st)
		}
	}

	// A server that never answers is given up on at the timeout.
	addr := fakeGame(t, func(c net.Conn, f Frame) { time.Sleep(2 * time.Second) })
	start := time.Now()
	if _, err := RequestCreateRoom(context.Background(), addr, req, 200*time.Millisecond); err == nil {
		t.Fatal("no error for a silent server")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("took %v to give up", time.Since(start))
	}

	// Nothing is listening.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	if _, err := RequestCreateRoom(context.Background(), dead, req, time.Second); err == nil {
		t.Fatal("no error for an unreachable server")
	}
}
