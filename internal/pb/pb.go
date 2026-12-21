// Package pb holds the wire messages of the game protocol.
//
// game.pb.go is generated from proto/game.proto by protoc-gen-go. This file
// adds the thin layer the rest of the server uses: the message ID constants,
// a table from ID to message type, and Marshal/Unmarshal helpers.
//
// Regenerate with (see the README for the one-time setup):
//
//	protoc -I proto --go_out=internal/pb --go_opt=paths=source_relative proto/game.proto
package pb

import (
	"strconv"

	"google.golang.org/protobuf/proto"
)

// Message is any generated protobuf message.
type Message = proto.Message

// Marshal encodes m. It fails only for a proto3 string field that is not
// valid UTF-8.
func Marshal(m Message) ([]byte, error) { return proto.Marshal(m) }

// MustMarshal is Marshal for messages built from known-good values (constant
// strings, raw bytes, numbers). It panics if m cannot be encoded.
func MustMarshal(m Message) []byte {
	b, err := proto.Marshal(m)
	if err != nil {
		panic("pb: " + err.Error())
	}
	return b
}

// Unmarshal decodes b into m, replacing its previous contents. Truncated
// input and strings that are not valid UTF-8 are rejected; unknown fields are
// skipped, so newer clients can add fields without breaking older servers.
func Unmarshal(b []byte, m Message) error { return proto.Unmarshal(b, m) }

// Message IDs. They are the MsgId enum of game.proto as uint16, which is the
// width of the field on the wire.
//
// Ranges: 1-999 gateway, 1000-1099 lobby, 1100-1999 room. The room range is
// split between the games, 100 IDs each: 1100-1199 sandbox, 1200-1299 sanctum.
// The next game takes the next hundred. The gateway sends the whole room range
// to the game server; the game answers what it does not know.
const (
	// Gateway.
	MsgLoginReq       = uint16(MsgId_LOGIN_REQ)
	MsgHeartbeatReq   = uint16(MsgId_HEARTBEAT_REQ)
	MsgHeartbeatRes   = uint16(MsgId_HEARTBEAT_RES)
	MsgTokenUpdateReq = uint16(MsgId_TOKEN_UPDATE_REQ)
	MsgUserInfoReq    = uint16(MsgId_USER_INFO_REQ)
	MsgUserInfoRes    = uint16(MsgId_USER_INFO_RES)
	MsgLoginRes       = uint16(MsgId_LOGIN_RES)
	MsgErrorRes       = uint16(MsgId_ERROR_RES)

	// Lobby.
	MsgWelcomeRes      = uint16(MsgId_WELCOME_RES)
	MsgListRoomsReq    = uint16(MsgId_LIST_ROOMS_REQ)
	MsgListRoomsRes    = uint16(MsgId_LIST_ROOMS_RES)
	MsgCreateRoomReq   = uint16(MsgId_CREATE_ROOM_REQ)
	MsgJoinRoomReq     = uint16(MsgId_JOIN_ROOM_REQ)
	MsgJoinedRes       = uint16(MsgId_JOINED_RES)
	MsgLeaveRoomReq    = uint16(MsgId_LEAVE_ROOM_REQ)
	MsgLeftRes         = uint16(MsgId_LEFT_RES)
	MsgStartGameReq    = uint16(MsgId_START_GAME_REQ)
	MsgMoveToRoomNoti  = uint16(MsgId_MOVE_TO_ROOM_NOTI)
	MsgMoveToLobbyNoti = uint16(MsgId_MOVE_TO_LOBBY_NOTI)
	MsgEnterGameReq    = uint16(MsgId_ENTER_GAME_REQ)
	MsgEnterGameRes    = uint16(MsgId_ENTER_GAME_RES)
	MsgRoomUpdateNoti  = uint16(MsgId_ROOM_UPDATE_NOTI)
	MsgRoomClosedNoti  = uint16(MsgId_ROOM_CLOSED_NOTI)

	// Room.
	MsgMoveReq          = uint16(MsgId_MOVE_REQ)
	MsgChatReq          = uint16(MsgId_CHAT_REQ)
	MsgChatNoti         = uint16(MsgId_CHAT_NOTI)
	MsgPlayerJoinedNoti = uint16(MsgId_PLAYER_JOINED_NOTI)
	MsgPlayerLeftNoti   = uint16(MsgId_PLAYER_LEFT_NOTI)
	MsgStateNoti        = uint16(MsgId_STATE_NOTI)

	// Room: sanctum.
	MsgSanctumStartReq  = uint16(MsgId_SANCTUM_START_REQ)
	MsgSanctumPlaceReq  = uint16(MsgId_SANCTUM_PLACE_REQ)
	MsgSanctumActReq    = uint16(MsgId_SANCTUM_ACT_REQ)
	MsgSanctumLeaveReq  = uint16(MsgId_SANCTUM_LEAVE_REQ)
	MsgSanctumLookReq   = uint16(MsgId_SANCTUM_LOOK_REQ)
	MsgSanctumRoomNoti  = uint16(MsgId_SANCTUM_ROOM_NOTI)
	MsgSanctumMapNoti   = uint16(MsgId_SANCTUM_MAP_NOTI)
	MsgSanctumPlacedRes = uint16(MsgId_SANCTUM_PLACED_RES)
	MsgSanctumTurnNoti  = uint16(MsgId_SANCTUM_TURN_NOTI)
	MsgSanctumActNoti   = uint16(MsgId_SANCTUM_ACT_NOTI)
	MsgSanctumEndNoti   = uint16(MsgId_SANCTUM_END_NOTI)
)

// Error codes, under the names the rest of the code uses.
const (
	ErrUnspecified       = ErrorCode_ERR_UNSPECIFIED
	ErrBadMessage        = ErrorCode_ERR_BAD_MESSAGE
	ErrUnknownMessage    = ErrorCode_ERR_UNKNOWN_MESSAGE
	ErrUnauthorized      = ErrorCode_ERR_UNAUTHORIZED
	ErrNotLoggedIn       = ErrorCode_ERR_NOT_LOGGED_IN
	ErrAlreadyLoggedIn   = ErrorCode_ERR_ALREADY_LOGGED_IN
	ErrRateLimited       = ErrorCode_ERR_RATE_LIMITED
	ErrServerUnavailable = ErrorCode_ERR_SERVER_UNAVAILABLE
	ErrInternal          = ErrorCode_ERR_INTERNAL
	ErrAlreadyInRoom     = ErrorCode_ERR_ALREADY_IN_ROOM
	ErrNotInRoom         = ErrorCode_ERR_NOT_IN_ROOM
	ErrRoomNotFound      = ErrorCode_ERR_ROOM_NOT_FOUND
	ErrRoomFull          = ErrorCode_ERR_ROOM_FULL
	ErrServerFull        = ErrorCode_ERR_SERVER_FULL
	ErrDuplicateLogin    = ErrorCode_ERR_DUPLICATE_LOGIN
	ErrNotRoomOwner      = ErrorCode_ERR_NOT_ROOM_OWNER
	ErrGameStarted       = ErrorCode_ERR_GAME_STARTED
	ErrNotAttendee       = ErrorCode_ERR_NOT_ATTENDEE
	ErrNoGameServer      = ErrorCode_ERR_NO_GAME_SERVER
	ErrServiceDenied     = ErrorCode_ERR_SERVICE_DENIED
	ErrQuotaExceeded     = ErrorCode_ERR_QUOTA_EXCEEDED
)

const (
	gameMin = 1000
	roomMin = 1100
	roomMax = 1999
)

// IsGameMsg reports whether id belongs to the game server (lobby or room).
// The gateway forwards exactly these IDs.
func IsGameMsg(id uint16) bool { return id >= gameMin }

// IsRoomMsg reports whether id is handled inside a room.
func IsRoomMsg(id uint16) bool { return id >= roomMin && id <= roomMax }

// newMessage maps every message ID to a constructor for its payload type. A
// nil constructor means the message has no body. A test checks that every
// MsgId in game.proto appears here.
var newMessage = map[uint16]func() Message{
	MsgLoginReq:       func() Message { return new(LoginReq) },
	MsgHeartbeatReq:   func() Message { return new(HeartbeatReq) },
	MsgHeartbeatRes:   func() Message { return new(HeartbeatRes) },
	MsgLoginRes:       func() Message { return new(LoginRes) },
	MsgErrorRes:       func() Message { return new(ErrorRes) },
	MsgTokenUpdateReq: func() Message { return new(TokenUpdateReq) },
	MsgUserInfoReq:    nil,
	MsgUserInfoRes:    func() Message { return new(UserInfoRes) },

	MsgWelcomeRes:      func() Message { return new(WelcomeRes) },
	MsgListRoomsReq:    nil,
	MsgListRoomsRes:    func() Message { return new(ListRoomsRes) },
	MsgCreateRoomReq:   func() Message { return new(CreateRoomReq) },
	MsgJoinRoomReq:     func() Message { return new(JoinRoomReq) },
	MsgJoinedRes:       func() Message { return new(JoinedRes) },
	MsgLeaveRoomReq:    nil,
	MsgLeftRes:         nil,
	MsgStartGameReq:    nil,
	MsgMoveToRoomNoti:  func() Message { return new(RoomInfo) },
	MsgMoveToLobbyNoti: nil,
	MsgEnterGameReq:    nil,
	MsgEnterGameRes:    func() Message { return new(JoinedRes) },
	MsgRoomUpdateNoti:  func() Message { return new(RoomInfo) },
	MsgRoomClosedNoti:  func() Message { return new(RoomInfo) },

	MsgMoveReq:          func() Message { return new(MoveReq) },
	MsgChatReq:          func() Message { return new(ChatReq) },
	MsgChatNoti:         func() Message { return new(ChatNoti) },
	MsgPlayerJoinedNoti: func() Message { return new(PlayerEvent) },
	MsgPlayerLeftNoti:   func() Message { return new(PlayerEvent) },
	MsgStateNoti:        func() Message { return new(StateNoti) },

	MsgSanctumStartReq:  nil,
	MsgSanctumPlaceReq:  func() Message { return new(Cell) },
	MsgSanctumActReq:    func() Message { return new(SanctumActReq) },
	MsgSanctumLeaveReq:  nil,
	MsgSanctumLookReq:   func() Message { return new(SanctumCharacter) },
	MsgSanctumRoomNoti:  func() Message { return new(SanctumRoomNoti) },
	MsgSanctumMapNoti:   func() Message { return new(SanctumMapNoti) },
	MsgSanctumPlacedRes: func() Message { return new(Cell) },
	MsgSanctumTurnNoti:  func() Message { return new(SanctumTurnNoti) },
	MsgSanctumActNoti:   func() Message { return new(SanctumActNoti) },
	MsgSanctumEndNoti:   func() Message { return new(SanctumEndNoti) },
}

// MsgName returns the proto enum name of id, or "MSG_<id>" if unknown.
func MsgName(id uint16) string {
	if _, ok := newMessage[id]; ok {
		return MsgId_name[int32(id)]
	}
	return "MSG_" + strconv.Itoa(int(id))
}

// NewMessage returns an empty message for decoding the payload of id. known
// is false for IDs that are not in the table; msg is nil for known IDs that
// carry no payload.
func NewMessage(id uint16) (msg Message, known bool) {
	newFn, ok := newMessage[id]
	if !ok {
		return nil, false
	}
	if newFn == nil {
		return nil, true
	}
	return newFn(), true
}
