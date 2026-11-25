package link

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := Frame{Kind: KindData, Session: 42, MsgID: 1013, Payload: []byte("hello")}
	if err := WriteFrame(&buf, in); err != nil {
		t.Fatal(err)
	}
	out, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if out.Kind != in.Kind || out.Session != in.Session || out.MsgID != in.MsgID || !bytes.Equal(out.Payload, in.Payload) {
		t.Fatalf("got %+v, want %+v", out, in)
	}
}

func TestFrameEmptyPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, Frame{Kind: KindDisconnect, Session: 7}); err != nil {
		t.Fatal(err)
	}
	out, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if out.Kind != KindDisconnect || out.Session != 7 || out.MsgID != 0 || len(out.Payload) != 0 {
		t.Fatalf("unexpected frame %+v", out)
	}
}

func TestFrameLimits(t *testing.T) {
	if err := WriteFrame(io.Discard, Frame{Payload: make([]byte, MaxFrameSize)}); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized write: got %v", err)
	}
	if _, err := ReadFrame(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff})); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized read: got %v", err)
	}
	// Anything shorter than kind + session + msg_id (11 bytes) is malformed.
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 3, 1, 2, 3})); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("short frame: got %v", err)
	}
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 10, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0})); !errors.Is(err, ErrBadFrame) {
		t.Fatalf("frame without msg_id: got %v", err)
	}
	// Header announces 20 bytes but the stream ends early.
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 20, 1, 0})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated frame: got %v", err)
	}
}

func TestLinkSendReceive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	got := make(chan Frame, 16)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		l := New(conn, 16)
		_ = l.Run(func(f Frame) { got <- f })
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	l := New(conn, 16)
	go l.Run(func(Frame) {})
	defer l.Close()

	for i := 0; i < 5; i++ {
		if !l.Send(Frame{Kind: KindData, Session: uint64(i), Payload: []byte{byte(i)}}) {
			t.Fatal("send failed")
		}
	}
	for i := 0; i < 5; i++ {
		select {
		case f := <-got:
			if f.Session != uint64(i) || f.Payload[0] != byte(i) {
				t.Fatalf("frame %d out of order: %+v", i, f)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for frame %d", i)
		}
	}
}

func TestSendClosesLinkWhenQueueFull(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	l := New(a, 1) // writer goroutine is never started, so the queue cannot drain
	if !l.Send(Frame{Kind: KindData}) {
		t.Fatal("first send should be queued")
	}
	if l.Send(Frame{Kind: KindData}) {
		t.Fatal("second send should fail on a full queue")
	}
	select {
	case <-l.Done():
	default:
		t.Fatal("link should be closed after overflow")
	}
}
