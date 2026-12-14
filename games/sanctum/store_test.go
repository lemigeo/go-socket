package sanctum

import (
	"context"
	"math/rand"
	"testing"
	"time"
)

// storeScenario runs against any Store, the in-memory one and MySQL alike.
// player must be a number (MySQL keys characters by a numeric user ID).
func storeScenario(t *testing.T, ctx context.Context, s Store, player string) {
	t.Helper()

	// A character is created once and then read back as it was.
	c1, err := s.LoadOrCreateCharacter(ctx, player, Character{Nickname: "first", Health: 100, Luck: 120})
	if err != nil || c1.ID == 0 || c1.Nickname != "first" || c1.Luck != 120 || c1.Health != 100 || c1.Money != 0 || c1.PlayerID != player {
		t.Fatalf("new character: %+v %v", c1, err)
	}
	c2, err := s.LoadOrCreateCharacter(ctx, player, Character{Nickname: "second", Health: 50, Luck: 999})
	if err != nil || c2.ID != c1.ID || c2.Nickname != "first" || c2.Luck != 120 {
		t.Fatalf("the character changed on the second load: %+v %v", c2, err)
	}

	// A map is stored once, however often the same one is made.
	b := GenerateBoard(rand.New(rand.NewSource(time.Now().UnixNano())), 4)
	id1, created, err := s.FindOrSaveMap(ctx, b.Hash(), b.Data())
	if err != nil || id1 == 0 || !created {
		t.Fatalf("new map: %d %v %v", id1, created, err)
	}
	id2, created, err := s.FindOrSaveMap(ctx, b.Hash(), b.Data())
	if err != nil || id2 != id1 || created {
		t.Fatalf("the same map again: %d %v %v", id2, created, err)
	}

	// A game is stored with its members and actions, and pays the reward.
	rec := GameRecord{
		RoomID: "7", MapID: id1, Reason: 1, StartedAt: time.Now().Add(-time.Minute), EndedAt: time.Now(),
		Members: []MemberRecord{{PlayerID: player, CharacterID: c1.ID, Nickname: "first", Luck: 120, StartHealth: 100, FinalHealth: 70, Alive: true, Winner: true, Reward: 100, TurnOrder: 1}},
		Actions: []ActionRecord{
			{Seq: 1, Turn: 1, PlayerID: player, CharacterID: c1.ID, From: Cell{1, 1}, To: Cell{1, 2}, Skill: Smite, Target: Cell{3, 3},
				Hits: []HitRecord{{PlayerID: "other", Damage: 30, Mult: 1, Health: 70}}, Lit: []Cell{{3, 3}}, At: time.Now()},
			{Seq: 2, Turn: 2, PlayerID: player, CharacterID: c1.ID, From: Cell{1, 2}, To: Cell{1, 2}, Target: Cell{-1, -1}, Skipped: true, At: time.Now()},
		},
	}
	gid, err := s.SaveGame(ctx, rec)
	if err != nil || gid == 0 {
		t.Fatalf("SaveGame: %d %v", gid, err)
	}
	c3, err := s.LoadOrCreateCharacter(ctx, player, Character{})
	if err != nil || c3.Money != 100 {
		t.Fatalf("money after the reward: %+v %v", c3, err)
	}
	if _, err := s.SaveGame(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if c4, _ := s.LoadOrCreateCharacter(ctx, player, Character{}); c4.Money != 200 {
		t.Fatalf("money after two rewards: %+v", c4)
	}
}

func TestMemoryStore(t *testing.T) { storeScenario(t, context.Background(), NewMemory(), "424250") }
