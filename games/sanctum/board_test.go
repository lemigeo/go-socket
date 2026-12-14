package sanctum

import (
	"math/rand"
	"testing"
)

func TestSizeFollowsThePlayers(t *testing.T) {
	want := map[int]int{1: 5, 2: 5, 3: 6, 4: 7, 5: 8, 6: 9, 9: 9}
	for players, size := range want {
		if got := SizeFor(players); got != size {
			t.Errorf("SizeFor(%d) = %d, want %d", players, got, size)
		}
	}
}

func TestGeneratedBoardsAreFairAndConnected(t *testing.T) {
	for players := MinPlayers; players <= MaxPlayers; players++ {
		for seed := int64(1); seed <= 60; seed++ {
			b := GenerateBoard(rand.New(rand.NewSource(seed)), players)
			if b.Size != SizeFor(players) {
				t.Fatalf("players %d: size %d", players, b.Size)
			}
			if free := b.FreeCells(); len(free) < players*2 {
				t.Fatalf("players %d seed %d: only %d free cells", players, seed, len(free))
			}
			if !b.connected() {
				t.Fatalf("players %d seed %d: the board has closed-off cells", players, seed)
			}
			sanctums := b.Sanctums()
			if len(sanctums) < 3 {
				t.Fatalf("players %d seed %d: %d sanctums", players, seed, len(sanctums))
			}
			for _, c := range sanctums {
				if !b.Walkable(c) {
					t.Fatalf("a sanctum on a mountain: %v", c)
				}
			}
		}
	}
}

func TestSameSeedSameMapAndHashIdentifiesIt(t *testing.T) {
	a := GenerateBoard(rand.New(rand.NewSource(7)), 3)
	b := GenerateBoard(rand.New(rand.NewSource(7)), 3)
	c := GenerateBoard(rand.New(rand.NewSource(8)), 3)
	if a.Hash() != b.Hash() {
		t.Fatal("the same board has two hashes")
	}
	if a.Hash() == c.Hash() {
		t.Fatal("two different boards share a hash")
	}
	// What is stored comes back as the same board.
	back, ok := BoardFromData(a.Data())
	if !ok || back.Hash() != a.Hash() {
		t.Fatal("the stored data does not rebuild the board")
	}
	if _, ok := BoardFromData(MapData{Size: 3}); ok {
		t.Fatal("a 3 x 3 board is not a board of this game")
	}
	if _, ok := BoardFromData(MapData{Size: 5, Mountains: []Cell{{9, 9}}}); ok {
		t.Fatal("a mountain outside the board was accepted")
	}
}

// board5 is a hand-made 5 x 5 board: a mountain at (2,2), a fence on the east
// edge of (0,0) and on the south edge of (4,0).
func board5() *Board {
	b := newBoard(5)
	b.mountain[b.idx(Cell{2, 2})] = true
	b.east[b.idx(Cell{0, 0})] = true
	b.south[b.idx(Cell{4, 0})] = true
	return b
}

func TestMovesStayOrOneStepWithoutWallsOrFences(t *testing.T) {
	b := board5()
	cases := []struct {
		from, to Cell
		ok       bool
		why      string
	}{
		{Cell{1, 1}, Cell{1, 1}, true, "stay"},
		{Cell{1, 1}, Cell{2, 1}, true, "step right"},
		{Cell{1, 1}, Cell{0, 1}, true, "step left"},
		{Cell{1, 1}, Cell{2, 2}, false, "diagonal"},
		{Cell{1, 1}, Cell{3, 1}, false, "two cells"},
		{Cell{1, 2}, Cell{2, 2}, false, "onto a mountain"},
		{Cell{2, 1}, Cell{2, 2}, false, "onto a mountain from above"},
		{Cell{0, 0}, Cell{1, 0}, false, "through a fence"},
		{Cell{1, 0}, Cell{0, 0}, false, "through a fence, the other way"},
		{Cell{0, 0}, Cell{0, 1}, true, "next to a fence"},
		{Cell{4, 0}, Cell{4, 1}, false, "through a south fence"},
		{Cell{4, 1}, Cell{4, 0}, false, "through a south fence, from below"},
		{Cell{0, 0}, Cell{-1, 0}, false, "off the board"},
		{Cell{4, 4}, Cell{5, 4}, false, "off the board, right"},
		{Cell{2, 2}, Cell{2, 2}, false, "standing on a mountain"},
	}
	for _, c := range cases {
		if got := b.CanMove(c.from, c.to); got != c.ok {
			t.Errorf("%s: CanMove(%v, %v) = %v, want %v", c.why, c.from, c.to, got, c.ok)
		}
	}
}

func areaSet(cs []Cell) map[Cell]bool {
	m := map[Cell]bool{}
	for _, c := range cs {
		if m[c] {
			panic("a cell twice in an area")
		}
		m[c] = true
	}
	return m
}

func TestSkillAreas(t *testing.T) {
	b := board5()

	// Strike: the 8 cells around, fewer at the edge, never the own cell.
	if got := b.Area(Strike, Cell{2, 2}, Cell{-1, -1}); len(got) != 8 || areaSet(got)[Cell{2, 2}] {
		t.Fatalf("strike in the middle: %v", got)
	}
	if got := b.Area(Strike, Cell{0, 0}, Cell{-1, -1}); len(got) != 3 {
		t.Fatalf("strike in the corner: %v", got)
	}
	if got := b.Area(Strike, Cell{2, 0}, Cell{-1, -1}); len(got) != 5 {
		t.Fatalf("strike on the edge: %v", got)
	}

	// Diagonal: four diagonals to the edge of the map.
	got := areaSet(b.Area(Diagonal, Cell{2, 2}, Cell{-1, -1}))
	if len(got) != 8 { // two cells in each of the four directions
		t.Fatalf("diagonal from the middle: %v", got)
	}
	for _, c := range []Cell{{1, 1}, {0, 0}, {3, 1}, {4, 0}, {1, 3}, {0, 4}, {3, 3}, {4, 4}} {
		if !got[c] {
			t.Errorf("diagonal from the middle misses %v", c)
		}
	}
	if len(b.Area(Diagonal, Cell{0, 0}, Cell{-1, -1})) != 4 { // one direction: (1,1) .. (4,4)
		t.Fatal("diagonal from the corner")
	}
	if got := b.Area(Diagonal, Cell{1, 0}, Cell{-1, -1}); len(got) != 4 { // (0,1) and (2,1), (3,2), (4,3)
		t.Fatalf("diagonal from the top edge: %v", got)
	}

	// Smite: the chosen cell, if it is on the board and not the own cell.
	if got := b.Area(Smite, Cell{0, 0}, Cell{4, 3}); len(got) != 1 || got[0] != (Cell{4, 3}) {
		t.Fatalf("smite: %v", got)
	}
	if len(b.Area(Smite, Cell{0, 0}, Cell{5, 5})) != 0 || len(b.Area(Smite, Cell{1, 1}, Cell{1, 1})) != 0 {
		t.Fatal("smite outside the board or on the own cell hit something")
	}
}

func TestRollIsDecidedByLuck(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 500; i++ {
		if dmg, mult, crit := Roll(rng, 10, 0); crit || mult != 1 || dmg != 10 {
			t.Fatalf("luck 0 gave %d %v %v", dmg, mult, crit)
		}
	}
	seen := map[int]int{}
	for i := 0; i < 2000; i++ {
		dmg, mult, crit := Roll(rng, 10, 1000)
		if !crit || (mult != 1.5 && mult != 2) {
			t.Fatalf("luck 1000 gave %d %v %v", dmg, mult, crit)
		}
		seen[dmg]++
	}
	if len(seen) != 2 || seen[15] < 800 || seen[20] < 800 {
		t.Fatalf("critical damage of a 10 hit: %v (want about half 15 and half 20)", seen)
	}
	// About one in four with luck 250.
	crits := 0
	for i := 0; i < 8000; i++ {
		if _, _, c := Roll(rng, 10, 250); c {
			crits++
		}
	}
	if crits < 1700 || crits > 2300 {
		t.Fatalf("luck 250 gave %d criticals in 8000 rolls", crits)
	}
	if d, _, _ := Roll(rand.New(rand.NewSource(3)), 15, 1000); d != 23 && d != 30 { // 22.5 rounds to 23
		t.Fatalf("15 with a critical hit: %d", d)
	}
}
