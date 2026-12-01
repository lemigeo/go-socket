package link

import "testing"

func TestEnterRoundTrip(t *testing.T) {
	in := Enter{PlayerID: "alice", RoomID: "42", RoomName: "방 이름 arena", MaxPlayers: 8}
	out, err := ParseEnter(in.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Fatalf("got %+v, want %+v", out, in)
	}
}

func TestParseEnterRejectsMalformed(t *testing.T) {
	good := Enter{PlayerID: "a", RoomID: "1", RoomName: "n", MaxPlayers: 2}.Marshal()
	cases := map[string][]byte{
		"empty":     nil,
		"truncated": good[:len(good)-1],
		"trailing":  append(append([]byte{}, good...), 0),
		"bad len":   {0xFF, 0xFF, 'x'},
	}
	for name, b := range cases {
		if _, err := ParseEnter(b); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}
