// Package sandbox is the first game and the reference for new ones: players
// walk around a 100 x 100 field and chat. It uses the shared messages of
// proto/game.proto (MOVE_REQ, CHAT_REQ and the notifications), IDs 1100-1199.
//
// A game in this repository is a package under games/ with
//
//   - a Game (gamehost.Game) that names the game and creates the room logic,
//   - the room logic (gamehost.RoomLogic): joins, leaves, messages, ticks,
//   - its own messages, in the ID range reserved for it (see internal/pb),
//
// plus one line in games/games.go. Everything else is in gamehost.
package sandbox

import (
	"github.com/lemigeo/go-socket/internal/gamehost"
)

// Name is the game's name in Redis and in the lobby's -game flag.
const Name = "sandbox"

type game struct{}

// New returns the game.
func New() gamehost.Game { return game{} }

func (game) Name() string { return Name }

func (game) NewRoom(env *gamehost.RoomEnv) gamehost.RoomLogic { return newRoom(env) }
