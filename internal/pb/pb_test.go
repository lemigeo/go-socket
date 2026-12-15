package pb

import (
	"encoding/hex"
	"math"
	"os"
	"regexp"
	"strconv"
	"testing"

	"google.golang.org/protobuf/proto"
)

func seq(start, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(start + i)
	}
	return b
}

// goldenVectors were produced by the official protobuf Python runtime from
// proto/game.proto (messages built with the values shown, then
// SerializeToString). They pin the generated Go code to the same wire format
// in both directions, which is what clients in other languages rely on.
var goldenVectors = []struct {
	name string
	hex  string
	want Message
}{
	{"LoginReq", "0a05616c696365", &LoginReq{Token: "alice"}},
	{"LoginReqKey", "0a05616c6963651220000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
		&LoginReq{Token: "alice", ClientPub: seq(0, 32)}},
	{"LoginRes", "0a20202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f",
		&LoginRes{ServerPub: seq(32, 32)}},
	{"LoginReqUnicode", "0a0ded959ceab8802ded86a0ed81b0", &LoginReq{Token: "한글-토큰"}},
	{"HeartbeatReq", "08fbd095ffbc31", &HeartbeatReq{ClientTimeMs: 1700000000123}},
	{"HeartbeatRes", "08fbd095ffbc3110c8d395ffbc31", &HeartbeatRes{ClientTimeMs: 1700000000123, ServerTimeMs: 1700000000456}},
	{"ErrorRes", "080d120c726f6f6d2069732066756c6c18f507", &ErrorRes{Code: ErrRoomFull, Message: "room is full", RequestId: 1013}},
	{"WelcomeRes", "0a05616c696365", &WelcomeRes{PlayerId: "alice"}},
	{"RoomInfo", "0a02723112056172656e6118022004", &RoomInfo{Id: "r1", Name: "arena", Players: 2, MaxPlayers: 4}},
	{"RoomInfoNegative", "0a02723218ffffffffffffffffff01", &RoomInfo{Id: "r2", Players: -1}},
	{"ListRoomsRes", "0a0f0a02723112056172656e61180220040a0d0a02723212056c6f6262792008", &ListRoomsRes{Rooms: []*RoomInfo{
		{Id: "r1", Name: "arena", Players: 2, MaxPlayers: 4},
		{Id: "r2", Name: "lobby", MaxPlayers: 8},
	}}},
	{"CreateRoomReq", "0a056172656e611004", &CreateRoomReq{Name: "arena", MaxPlayers: 4}},
	{"JoinRoomReq", "0a027231", &JoinRoomReq{RoomId: "r1"}},
	{"PlayerState", "0a05616c69636515000048411d000050c0", &PlayerState{Id: "alice", X: 12.5, Y: -3.25}},
	{"JoinedRes", "0a0f0a02723112056172656e61180220041203626f621a110a05616c69636515000048411d000050c01a0a0a03626f621d0080c742", &JoinedRes{
		Room: &RoomInfo{Id: "r1", Name: "arena", Players: 2, MaxPlayers: 4},
		You:  "bob",
		Players: []*PlayerState{
			{Id: "alice", X: 12.5, Y: -3.25},
			{Id: "bob", Y: 99.75},
		},
	}},
	{"JoinedResEmptyRoom", "0a00", &JoinedRes{Room: &RoomInfo{}}},
	{"MoveReq", "0d0000803f15000000bf", &MoveReq{Dx: 1, Dy: -0.5}},
	{"MoveReqInf", "0d0000807f15000080ff", &MoveReq{Dx: float32(math.Inf(1)), Dy: float32(math.Inf(-1))}},
	{"MoveReqZero", "", &MoveReq{}},
	{"ChatReq", "0a0c68656c6c6f20ec9588eb8595", &ChatReq{Text: "hello 안녕"}},
	{"ChatNoti", "0a05616c69636512026869", &ChatNoti{From: "alice", Text: "hi"}},
	{"PlayerEvent", "0a056361726f6c", &PlayerEvent{PlayerId: "carol"}},
	{"StateNoti", "08ffffffffffffffffff01120d0a0161150000c03f1d00002040", &StateNoti{
		Tick:    math.MaxUint64,
		Players: []*PlayerState{{Id: "a", X: 1.5, Y: 2.5}},
	}},
}

func TestGoldenVectors(t *testing.T) {
	for _, v := range goldenVectors {
		t.Run(v.name, func(t *testing.T) {
			raw, err := hex.DecodeString(v.hex)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Marshal(v.want)
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(got) != v.hex {
				t.Errorf("encoded %x, want %s", got, v.hex)
			}
			dec := v.want.ProtoReflect().New().Interface()
			if err := Unmarshal(raw, dec); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(dec, v.want) {
				t.Errorf("decoded %v, want %v", dec, v.want)
			}
		})
	}
}

func TestMalformedInputIsRejected(t *testing.T) {
	cases := map[string][]byte{
		"truncated string":  {0x0a, 0x05, 'a'},
		"truncated varint":  {0x08, 0x80},
		"invalid UTF-8":     {0x0a, 0x02, 0xff, 0xfe},
		"field number zero": {0x00, 0x01},
	}
	for name, b := range cases {
		if err := Unmarshal(b, new(LoginReq)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestUnknownFieldsAreSkipped(t *testing.T) {
	// LoginReq{token:"alice"} followed by an unknown varint field 15.
	raw, _ := hex.DecodeString("0a05616c696365" + "7807")
	var m LoginReq
	if err := Unmarshal(raw, &m); err != nil || m.Token != "alice" {
		t.Fatalf("got %v, %v", &m, err)
	}
}

func TestUnmarshalResetsReceiver(t *testing.T) {
	m := &LoginReq{Token: "old", ClientPub: []byte{1}}
	if err := Unmarshal([]byte{0x0a, 0x03, 'n', 'e', 'w'}, m); err != nil {
		t.Fatal(err)
	}
	if m.Token != "new" || m.ClientPub != nil {
		t.Fatalf("got %v", m)
	}
}

func TestMarshalRejectsInvalidUTF8(t *testing.T) {
	if _, err := Marshal(&ChatReq{Text: "\xff"}); err == nil {
		t.Fatal("proto3 strings must be valid UTF-8")
	}
}

func TestRegistry(t *testing.T) {
	if got := MsgName(MsgJoinRoomReq); got != "JOIN_ROOM_REQ" {
		t.Fatalf("MsgName = %q", got)
	}
	if got := MsgName(4242); got != "MSG_4242" {
		t.Fatalf("unknown MsgName = %q", got)
	}
	if got := MsgName(0); got != "MSG_0" {
		t.Fatalf("ID 0 is not a message: %q", got)
	}
	if m, known := NewMessage(MsgJoinRoomReq); !known || m == nil {
		t.Fatal("JOIN_ROOM_REQ should have a message")
	}
	if m, known := NewMessage(MsgLeaveRoomReq); !known || m != nil {
		t.Fatal("LEAVE_ROOM_REQ is known but has no payload")
	}
	if _, known := NewMessage(4242); known {
		t.Fatal("4242 should be unknown")
	}
}

func TestMessageIDRanges(t *testing.T) {
	if IsGameMsg(999) || !IsGameMsg(1000) {
		t.Fatal("game range should start at 1000")
	}
	if IsRoomMsg(1099) || !IsRoomMsg(1100) || !IsRoomMsg(1999) || IsRoomMsg(2000) {
		t.Fatal("room range should be 1100-1999")
	}
	for id := range newMessage {
		if id >= 1300 { // 1100-1199 is the sandbox game, 1200-1299 sanctum; the next games define their own messages
			t.Errorf("%s = %d is outside every documented range", MsgName(id), id)
		}
	}
}

// TestMatchesProtoFile fails when proto/game.proto was edited but protoc was
// not run again: the generated enums must equal the ones in the .proto file,
// and every message ID must be in the table above.
func TestMatchesProtoFile(t *testing.T) {
	src, err := os.ReadFile("../../proto/game.proto")
	if err != nil {
		t.Fatal(err)
	}
	enumRe := regexp.MustCompile(`(?s)enum\s+(\w+)\s*\{(.*?)\}`)
	valRe := regexp.MustCompile(`(?m)^\s*([A-Z0-9_]+)\s*=\s*(\d+)\s*;`)

	enums := map[string]map[string]int32{}
	for _, m := range enumRe.FindAllStringSubmatch(string(src), -1) {
		vals := map[string]int32{}
		for _, v := range valRe.FindAllStringSubmatch(m[2], -1) {
			n, _ := strconv.Atoi(v[2])
			vals[v[1]] = int32(n)
		}
		enums[m[1]] = vals
	}

	same := func(enum string, want, generated map[string]int32) {
		if len(want) == 0 {
			t.Fatalf("enum %s not found in game.proto", enum)
		}
		for name, n := range want {
			if got, ok := generated[name]; !ok || got != n {
				t.Errorf("%s.%s = %d in game.proto, generated code has %d (present=%v): run protoc again", enum, name, n, got, ok)
			}
		}
		for name := range generated {
			if _, ok := want[name]; !ok {
				t.Errorf("%s.%s is in the generated code but not in game.proto: run protoc again", enum, name)
			}
		}
	}
	same("MsgId", enums["MsgId"], MsgId_value)
	same("ErrorCode", enums["ErrorCode"], ErrorCode_value)

	for id := range MsgId_name {
		if id == 0 {
			continue // MSG_ID_UNSPECIFIED
		}
		if _, ok := newMessage[uint16(id)]; !ok {
			t.Errorf("MsgId %s = %d has no entry in newMessage", MsgId_name[id], id)
		}
	}
}

// FuzzUnmarshal feeds arbitrary bytes to every message decoder. Decoding
// must never panic, and anything that decodes must survive a re-encode.
func FuzzUnmarshal(f *testing.F) {
	for _, v := range goldenVectors {
		raw, _ := hex.DecodeString(v.hex)
		f.Add(uint8(0), raw)
		f.Add(uint8(7), raw)
	}
	var ids []uint16
	for id, newFn := range newMessage {
		if newFn != nil {
			ids = append(ids, id)
		}
	}
	f.Fuzz(func(t *testing.T, sel uint8, data []byte) {
		id := ids[int(sel)%len(ids)]
		m, _ := NewMessage(id)
		if err := Unmarshal(data, m); err != nil {
			return
		}
		out, err := Marshal(m)
		if err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
		again, _ := NewMessage(id)
		if err := Unmarshal(out, again); err != nil {
			t.Fatalf("re-decode of own output failed: %v", err)
		}
		if !proto.Equal(m, again) {
			t.Fatalf("round trip changed the message: %v != %v", m, again)
		}
	})
}
