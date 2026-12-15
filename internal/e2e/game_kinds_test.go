package e2e

import (
	"testing"

	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/registry"
)

// renamed is a game server's game under another name, which stands for a
// second game next to the sandbox.
type renamed struct {
	gamehost.Game
	name string
}

func (r renamed) Name() string { return r.name }

func asGame(name string) func(*gamehost.Config) {
	return func(c *gamehost.Config) { c.Game = renamed{c.Game, name} }
}

// A lobby only asks the game servers that run its game. The room of a lobby
// for "puzzle" is played on the puzzle server, not on the sandbox server that
// has fewer rooms; and without a puzzle server the start fails.
func TestLobbyOnlyUsesGameServersOfItsGame(t *testing.T) {
	s := startStack(t, gateway.Config{}) // game-1 runs the sandbox
	s.lobbyGame = "puzzle"
	gw := s.addLobby("lobby-puzzle")

	alice, bob := dialAddr(t, gw), dialAddr(t, gw)
	alice.login("alice")
	bob.login("bob")
	id := alice.createRoom("puzzles")
	bob.joinRoom(id)

	alice.send(pb.MsgStartGameReq, nil)
	alice.expectError(pb.ErrNoGameServer)

	s.addGameServer("puzzle-1", asGame("puzzle"))
	s.addGameServer("puzzle-2", asGame("puzzle"))
	alice.send(pb.MsgStartGameReq, nil)
	alice.expect(pb.MsgMoveToRoomNoti)
	bob.expect(pb.MsgMoveToRoomNoti)
	waitFor(t, "alice to be on a puzzle server", func() bool {
		return s.locationIs("alice", registry.TypeGame, "puzzle-1") || s.locationIs("alice", registry.TypeGame, "puzzle-2")
	})
	alice.enterGame()
	bob.enterGame()

	// The game servers keep their game in the registry.
	for name, want := range map[string]string{"game-1": "sandbox", "puzzle-1": "puzzle", "puzzle-2": "puzzle"} {
		info, ok := s.reg.Server(registry.TypeGame, name)
		if !ok || info.Game != want {
			t.Errorf("%s: %+v, want game %q", name, info, want)
		}
	}
}
