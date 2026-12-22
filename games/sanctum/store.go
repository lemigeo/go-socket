package sanctum

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"
)

// Character is a player's character. It lives on in the database from game
// to game; only its game money changes (a reward) and, for now, nothing else.
type Character struct {
	ID       uint64
	PlayerID string
	Nickname string
	Health   int   // the health it starts a game with
	Luck     int   // chance of a critical hit, in 1/1000
	Money    int64 // game money

	// The dango's look: indexes into the client's shapes, faces and colors.
	Shape, Face, Color int
}

// Look limits: how many shapes, faces and colors the client draws. A look
// outside them is refused, so every client can draw every character.
const (
	ShapeCount = 3
	FaceCount  = 8
	ColorCount = 10
)

// ValidLook reports whether shape, face and color are all in range.
func ValidLook(shape, face, color int) bool {
	return shape >= 0 && shape < ShapeCount && face >= 0 && face < FaceCount && color >= 0 && color < ColorCount
}

// HitRecord is one character hit by one action.
type HitRecord struct {
	PlayerID string  `json:"player_id"`
	Damage   int     `json:"damage"`
	Critical bool    `json:"critical,omitempty"`
	Mult     float64 `json:"multiplier"`
	Health   int     `json:"health"` // left after the hit
	Dead     bool    `json:"dead,omitempty"`
}

// ActionRecord is the result of one turn: where the character went, what it
// used and what that did.
type ActionRecord struct {
	Seq         int // order in the game, from 1
	Turn        int
	PlayerID    string
	CharacterID uint64
	From, To    Cell
	Skill       Skill // 0 when the turn was skipped
	Target      Cell  // the chosen cell of a Smite; (-1, -1) for the others
	Skipped     bool
	Hits        []HitRecord
	Lit         []Cell // sanctums that lit up with this action
	At          time.Time
}

// MemberRecord is one character in a game: which player played with which
// character.
type MemberRecord struct {
	PlayerID    string
	CharacterID uint64
	Nickname    string
	Luck        int
	StartHealth int
	FinalHealth int
	Alive       bool
	Winner      bool
	Reward      int64
	TurnOrder   int // from 1
}

// GameRecord is a game that was played: on which map, who played, what they
// did. SaveGame writes it with the rewards in one go.
type GameRecord struct {
	RoomID    string
	MapID     uint64 // 0 when the map could not be stored
	Reason    int    // a pb.SanctumEndReason
	StartedAt time.Time
	EndedAt   time.Time
	Members   []MemberRecord
	Actions   []ActionRecord
}

// Store is where sanctum keeps what outlives a room. Its methods block, so
// the room never calls them itself: it hands them to Config.Run and picks up
// the result with RoomEnv.Post.
type Store interface {
	// LoadOrCreateCharacter returns the character of the player, creating it
	// from def (nickname, health, luck) when the player has none yet.
	LoadOrCreateCharacter(ctx context.Context, playerID string, def Character) (Character, error)
	// SaveLook stores the dango's look of the player's character.
	SaveLook(ctx context.Context, playerID string, shape, face, color int) error
	// FindOrSaveMap looks for a map with this hash and stores the map when
	// there is none. It returns the map's ID and whether it was stored now.
	FindOrSaveMap(ctx context.Context, hash string, data MapData) (id uint64, created bool, err error)
	// SaveGame stores the game with its members and actions, and adds each
	// member's reward to its character's game money, as one unit. It
	// returns the game's ID.
	SaveGame(ctx context.Context, rec GameRecord) (id uint64, err error)
}

// ErrBadPlayerID is returned by the MySQL store for a player ID that is not a number.
var ErrBadPlayerID = errors.New("sanctum: the player ID is not a number")

// Memory is a Store that keeps everything in the process, for development
// and tests. Nothing survives a restart.
type Memory struct {
	mu         sync.Mutex
	nextChar   uint64
	chars      map[string]*Character
	maps       map[string]uint64
	mapData    map[uint64]MapData
	games      []GameRecord
	nextGameID uint64
	// FailCharacters and FailMaps and FailSave make the matching calls fail, for tests.
	FailCharacters, FailMaps, FailSave bool
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{chars: map[string]*Character{}, maps: map[string]uint64{}, mapData: map[uint64]MapData{}}
}

var errFailed = errors.New("sanctum: the store failed (test)")

func (m *Memory) LoadOrCreateCharacter(_ context.Context, playerID string, def Character) (Character, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailCharacters {
		return Character{}, errFailed
	}
	if c, ok := m.chars[playerID]; ok {
		return *c, nil
	}
	m.nextChar++
	def.ID, def.PlayerID = m.nextChar, playerID
	m.chars[playerID] = &def
	return def, nil
}

func (m *Memory) SaveLook(_ context.Context, playerID string, shape, face, color int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailCharacters {
		return errFailed
	}
	c, ok := m.chars[playerID]
	if !ok {
		return ErrBadPlayerID
	}
	c.Shape, c.Face, c.Color = shape, face, color
	return nil
}

func (m *Memory) FindOrSaveMap(_ context.Context, hash string, data MapData) (uint64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailMaps {
		return 0, false, errFailed
	}
	if id, ok := m.maps[hash]; ok {
		return id, false, nil
	}
	id := uint64(len(m.maps) + 1)
	m.maps[hash] = id
	m.mapData[id] = data
	return id, true, nil
}

func (m *Memory) SaveGame(_ context.Context, rec GameRecord) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailSave {
		return 0, errFailed
	}
	for _, mem := range rec.Members {
		if c := m.chars[mem.PlayerID]; c != nil {
			c.Money += mem.Reward
		}
	}
	m.nextGameID++
	m.games = append(m.games, rec)
	return m.nextGameID, nil
}

// Character returns the stored character of a player.
func (m *Memory) Character(playerID string) (Character, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.chars[playerID]; ok {
		return *c, true
	}
	return Character{}, false
}

// Games returns the saved games, oldest first.
func (m *Memory) Games() []GameRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]GameRecord(nil), m.games...)
}

// Maps returns how many different maps are stored.
func (m *Memory) Maps() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.maps)
}

// MapOf returns the stored map data.
func (m *Memory) MapOf(id uint64) (MapData, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.mapData[id]
	return d, ok
}

func parseID(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}
