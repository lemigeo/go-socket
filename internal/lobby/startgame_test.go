package lobby

import (
	"reflect"
	"testing"

	"github.com/lemigeo/go-socket/internal/registry"
)

func names(list []registry.ServerInfo) []string {
	var out []string
	for _, s := range list {
		out = append(out, s.Name)
	}
	return out
}

func TestPickGameServers(t *testing.T) {
	g := func(name string, rooms, max int) registry.ServerInfo {
		return registry.ServerInfo{Type: registry.TypeGame, Name: name, IP: "10.0.0.1", Port: 9000, Rooms: rooms, MaxRooms: max}
	}
	for _, tc := range []struct {
		name string
		in   []registry.ServerInfo
		want []string
	}{
		{"fewest rooms first", []registry.ServerInfo{g("a", 5, 10), g("b", 1, 10), g("c", 3, 10)}, []string{"b", "c", "a"}},
		{"ties by name", []registry.ServerInfo{g("z", 2, 10), g("m", 2, 10), g("a", 2, 10)}, []string{"a", "m", "z"}},
		{"full servers are out", []registry.ServerInfo{g("a", 10, 10), g("b", 11, 10), g("c", 9, 10)}, []string{"c"}},
		{"a server without room capacity is out", []registry.ServerInfo{g("a", 0, 0), g("b", 0, 1)}, []string{"b"}},
		{"incomplete entries are out", []registry.ServerInfo{
			{Name: "noip", Port: 9000, MaxRooms: 5},
			{Name: "noport", IP: "10.0.0.1", MaxRooms: 5},
			g("ok", 0, 5),
		}, []string{"ok"}},
		{"none", nil, nil},
	} {
		got := names(pickGameServers(tc.in))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPickGameServersDoesNotChangeItsInput(t *testing.T) {
	in := []registry.ServerInfo{
		{Name: "b", IP: "x", Port: 1, Rooms: 2, MaxRooms: 9},
		{Name: "a", IP: "x", Port: 1, Rooms: 1, MaxRooms: 9},
	}
	pickGameServers(in)
	if in[0].Name != "b" {
		t.Fatal("the input slice was reordered")
	}
}
