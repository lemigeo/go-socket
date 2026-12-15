package link

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"
)

// Status bytes of a KindCreateRoomRes frame.
const (
	CreateOK        byte = 0 // the room exists and is reserved for the attendees
	CreateFull      byte = 1 // the game server hosts as many rooms as it can
	CreateBad       byte = 2 // the request is invalid
	CreateConflict  byte = 3 // a room with this ID exists for other attendees
	CreateWrongGame byte = 4 // the game server runs another game than the request names
	maxAttendees         = 1024
	maxCreateString      = 0xFFFF
)

// ErrBadCreateRoom is returned by ParseCreateRoom for a malformed payload.
var ErrBadCreateRoom = errors.New("link: malformed create-room payload")

// CreateRoom is the payload of a KindCreateRoom frame: the room a started game
// plays in and the players allowed to enter it.
type CreateRoom struct {
	RoomID     string
	RoomName   string
	Game       string // the game the room is for; the game server must run it
	Owner      string // the player that started the game (may be empty); games can give the creator special rights
	MaxPlayers uint16
	Attendees  []string
}

// Marshal encodes c: RoomID, RoomName, Game and Owner as uint16-length-prefixed strings,
// MaxPlayers (uint16), the attendee count (uint16) and the attendees as
// uint16-length-prefixed strings. Strings longer than 65535 bytes are cut.
func (c CreateRoom) Marshal() []byte {
	buf := make([]byte, 0, 64)
	put := func(s string) {
		if len(s) > maxCreateString {
			s = s[:maxCreateString]
		}
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(s)))
		buf = append(buf, s...)
	}
	put(c.RoomID)
	put(c.RoomName)
	put(c.Game)
	put(c.Owner)
	buf = binary.BigEndian.AppendUint16(buf, c.MaxPlayers)
	n := len(c.Attendees)
	if n > maxAttendees {
		n = maxAttendees
	}
	buf = binary.BigEndian.AppendUint16(buf, uint16(n))
	for _, a := range c.Attendees[:n] {
		put(a)
	}
	return buf
}

// ParseCreateRoom decodes the payload of a KindCreateRoom frame.
func ParseCreateRoom(b []byte) (CreateRoom, error) {
	var c CreateRoom
	str := func() (string, bool) {
		if len(b) < 2 {
			return "", false
		}
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		if len(b) < n {
			return "", false
		}
		s := string(b[:n])
		b = b[n:]
		return s, true
	}
	var ok bool
	if c.RoomID, ok = str(); !ok {
		return CreateRoom{}, ErrBadCreateRoom
	}
	if c.RoomName, ok = str(); !ok {
		return CreateRoom{}, ErrBadCreateRoom
	}
	if c.Game, ok = str(); !ok {
		return CreateRoom{}, ErrBadCreateRoom
	}
	if c.Owner, ok = str(); !ok {
		return CreateRoom{}, ErrBadCreateRoom
	}
	if len(b) < 4 {
		return CreateRoom{}, ErrBadCreateRoom
	}
	c.MaxPlayers = binary.BigEndian.Uint16(b)
	n := int(binary.BigEndian.Uint16(b[2:]))
	b = b[4:]
	if n > maxAttendees {
		return CreateRoom{}, ErrBadCreateRoom
	}
	c.Attendees = make([]string, 0, n)
	for i := 0; i < n; i++ {
		a, ok := str()
		if !ok {
			return CreateRoom{}, ErrBadCreateRoom
		}
		c.Attendees = append(c.Attendees, a)
	}
	if len(b) != 0 {
		return CreateRoom{}, ErrBadCreateRoom
	}
	return c, nil
}

// RequestCreateRoom asks the game server at addr to create a room and returns
// its status byte. It uses a short-lived connection of its own, so no state is
// shared between callers. timeout bounds dialing and the whole exchange.
func RequestCreateRoom(ctx context.Context, addr string, req CreateRoom, timeout time.Duration) (byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	const reqID = 1
	if err := WriteFrame(conn, Frame{Kind: KindCreateRoom, Session: reqID, Payload: req.Marshal()}); err != nil {
		return 0, err
	}
	f, err := ReadFrame(conn)
	if err != nil {
		return 0, err
	}
	if f.Kind != KindCreateRoomRes || f.Session != reqID || len(f.Payload) != 1 {
		return 0, fmt.Errorf("link: unexpected answer (kind %d)", f.Kind)
	}
	return f.Payload[0], nil
}
