package sanctum

import (
	"context"
	"fmt"
	"hash/fnv"
	"math/rand"
	"time"

	"github.com/lemigeo/go-socket/internal/gamehost"
)

// Name is the game's name in Redis and in the -game flags.
const Name = "sanctum"

// Config tunes the game. A zero value selects the default.
type Config struct {
	// Store keeps characters, maps and the logs. Default: NewMemory(), which
	// forgets everything when the process ends.
	Store Store
	// Run executes one blocking job (a Store call) off the room's goroutine.
	// The jobs of a server can share one worker (store.Worker) so the
	// database sees one statement at a time; the default starts a goroutine
	// per job, with a timeout of its own.
	Run func(job func(ctx context.Context))

	WaitTime  time.Duration // how long a room waits for its creator to start the game (30s)
	PlaceTime time.Duration // how long the characters have to choose their start cells (20s)
	TurnTime  time.Duration // one character's turn (10s); NoTurnLimit waits for the character without a time limit
	GameTime  time.Duration // the game ends after this much play (3m)

	Reward    int64 // game money for every character that is alive at the end; 0 gives none, below 0 is refused by Validate (the default of 100 belongs to the command's flag)
	MaxHealth int   // health of a new character (100)
	// A new character gets a random luck from LuckMin to LuckMax, in 1/1000
	// (the chance of a critical hit). It is rolled once, when the character is
	// created; the character keeps it.
	LuckMin, LuckMax int // 50 and 300

	// Bot fills rooms that did not get their players with bots (off by default).
	Bot BotConfig

	// Seed makes the random choices of the rooms repeatable; 0 seeds every room differently.
	Seed int64
}

// NoTurnLimit as Config.TurnTime lets a turn last until the character acts (the game's
// GameTime still ends the game). The command maps its flag value 0 to it.
const NoTurnLimit time.Duration = -1

// Validate reports a setting that cannot be used. Reward is added to the
// characters' money, which the database keeps unsigned: a negative reward
// would make the write that saves the whole game fail.
func (c Config) Validate() error {
	if c.Reward < 0 {
		return fmt.Errorf("sanctum: reward must not be negative (got %d)", c.Reward)
	}
	return c.Bot.validate()
}

func (c *Config) setDefaults() {
	if c.Store == nil {
		c.Store = NewMemory()
	}
	if c.Run == nil {
		c.Run = func(job func(ctx context.Context)) {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				job(ctx)
			}()
		}
	}
	if c.WaitTime <= 0 {
		c.WaitTime = 30 * time.Second
	}
	if c.PlaceTime <= 0 {
		c.PlaceTime = 20 * time.Second
	}
	if c.TurnTime == 0 {
		c.TurnTime = 10 * time.Second
	}
	if c.GameTime <= 0 {
		c.GameTime = 3 * time.Minute
	}
	if c.MaxHealth <= 0 {
		c.MaxHealth = 100
	}
	if c.LuckMin <= 0 {
		c.LuckMin = 50
	}
	if c.LuckMax < c.LuckMin {
		c.LuckMax = c.LuckMin
		if c.LuckMax < 300 {
			c.LuckMax = 300
		}
	}
	if c.LuckMax > 1000 {
		c.LuckMax = 1000
	}
}

type game struct {
	cfg Config
}

// New returns the game.
func New(cfg Config) gamehost.Game {
	cfg.setDefaults()
	return &game{cfg: cfg}
}

func (g *game) Name() string { return Name }

// MaxPlayers is the most characters a board holds (gamehost.Capped).
func (g *game) MaxPlayers() int { return MaxPlayers }

func (g *game) NewRoom(env *gamehost.RoomEnv) gamehost.RoomLogic {
	seed := g.cfg.Seed
	if seed == 0 {
		h := fnv.New64a()
		h.Write([]byte(env.ID()))
		seed = time.Now().UnixNano() ^ int64(h.Sum64())
	}
	return newRoom(&g.cfg, env, rand.New(rand.NewSource(seed)))
}
