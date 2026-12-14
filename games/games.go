// Package games lists the games a game server can run. A game is a package
// under games/ (see games/sandbox for the shape); adding one means one line in
// New and one in Names. cmd/gameserver picks the game by name with -game.
package games

import (
	"sort"

	"github.com/lemigeo/go-socket/games/sanctum"
	"github.com/lemigeo/go-socket/games/sandbox"
	"github.com/lemigeo/go-socket/internal/gamehost"
)

// Options is what the games are built from: the parts of the server that are
// not the game's own, such as its database.
type Options struct {
	Sanctum sanctum.Config
}

// constructors makes each game from the options.
var constructors = map[string]func(Options) gamehost.Game{
	sandbox.Name: func(Options) gamehost.Game { return sandbox.New() },
	sanctum.Name: func(o Options) gamehost.Game { return sanctum.New(o.Sanctum) },
}

// New returns the game with this name.
func New(name string, o Options) (gamehost.Game, bool) {
	mk, ok := constructors[name]
	if !ok {
		return nil, false
	}
	return mk(o), true
}

// Names returns the names of all games, sorted.
func Names() []string {
	var out []string
	for n := range constructors {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
