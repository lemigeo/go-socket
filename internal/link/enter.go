package link

import (
	"encoding/binary"
	"errors"
)

// ErrBadEnter is returned by ParseEnter for a malformed payload.
var ErrBadEnter = errors.New("link: malformed enter payload")

// Enter is the payload of a KindEnter frame: the player that asks to enter
// the game. The gateway fills in only PlayerID (the authenticated ID); which
// room the player may enter is up to the reservation the lobby server made
// with a KindCreateRoom frame. RoomID, RoomName and MaxPlayers are not used
// any more and stay empty.
type Enter struct {
	PlayerID   string
	RoomID     string
	RoomName   string
	MaxPlayers uint16
}

// Marshal encodes e as three length-prefixed strings (uint16, big endian)
// followed by MaxPlayers (uint16). A string longer than 65535 bytes is cut.
func (e Enter) Marshal() []byte {
	buf := make([]byte, 0, 8+len(e.PlayerID)+len(e.RoomID)+len(e.RoomName))
	for _, s := range []string{e.PlayerID, e.RoomID, e.RoomName} {
		if len(s) > 0xFFFF {
			s = s[:0xFFFF]
		}
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(s)))
		buf = append(buf, s...)
	}
	return binary.BigEndian.AppendUint16(buf, e.MaxPlayers)
}

// ParseEnter decodes the payload of a KindEnter frame.
func ParseEnter(b []byte) (Enter, error) {
	var e Enter
	fields := []*string{&e.PlayerID, &e.RoomID, &e.RoomName}
	for _, f := range fields {
		if len(b) < 2 {
			return Enter{}, ErrBadEnter
		}
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		if len(b) < n {
			return Enter{}, ErrBadEnter
		}
		*f = string(b[:n])
		b = b[n:]
	}
	if len(b) != 2 {
		return Enter{}, ErrBadEnter
	}
	e.MaxPlayers = binary.BigEndian.Uint16(b)
	return e, nil
}
