package sanctum

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"
)

// A small simulator of the game for bots only, to compare the levels without a
// server and without waiting for turns. It uses the board, the skills and the
// bot code of the game; only the turn loop is written again here (it follows
// room.onAct). Use it to adjust BotParams: run
//
//	BOT_GAMES=500 go test -run TestBotTournament -v ./games/sanctum
//
// and read the table in the log.

type simPlayer struct {
	level  int
	pos    Cell
	start  Cell
	health int
	alive  bool
	cd     [4]int
	luck   int
}

// simGame plays one game of bots with the given levels and returns the index
// of the winner (the character with the most health when one is left or the
// turns run out), or -1 for a draw.
func simGame(rng *rand.Rand, levels []int, params map[int]BotParams, maxTurns int) int {
	n := len(levels)
	board := GenerateBoard(rng, n)
	free := board.FreeCells()
	rng.Shuffle(len(free), func(i, j int) { free[i], free[j] = free[j], free[i] })
	ps := make([]*simPlayer, n)
	for i, l := range levels {
		ps[i] = &simPlayer{level: l, pos: free[i], start: free[i], health: 100, alive: true, luck: 50 + rng.Intn(251)}
	}
	var actions []ActionRecord
	id := func(i int) string { return fmt.Sprintf("p%d", i) }
	aliveN := func() (c int) {
		for _, p := range ps {
			if p.alive {
				c++
			}
		}
		return
	}
	occupied := func(c Cell, except int) bool {
		for i, q := range ps {
			if i != except && q.alive && q.pos == c {
				return true
			}
		}
		return false
	}
	lit := map[Cell]bool{}
	cur := -1
	for turn := 1; turn <= maxTurns && aliveN() > 1; turn++ {
		for i := 1; i <= n; i++ {
			if idx := (cur + i) % n; ps[idx].alive {
				cur = idx
				break
			}
		}
		p := ps[cur]
		for _, s := range Skills {
			if p.cd[s] > 0 {
				p.cd[s]--
			}
		}
		seats := make([]botSeat, n)
		for i, q := range ps {
			seats[i] = botSeat{ID: id(i), Health: q.health, Alive: q.alive}
		}
		seats[cur].Pos, seats[cur].Start, seats[cur].CD = p.pos, p.start, p.cd
		v := newBotView(board, seats, cur, actions)
		played := false
		for _, a := range v.plan(params[p.level], p.luck, rng) {
			def, _ := Def(a.Skill)
			if p.cd[a.Skill] > 0 || !board.CanMove(p.pos, a.Move) || occupied(a.Move, cur) {
				continue
			}
			from := p.pos
			p.pos = a.Move
			p.cd[a.Skill] = def.Cooldown
			var hits []HitRecord
			var newly []Cell
			for _, c := range board.Area(a.Skill, p.pos, a.Target) {
				if board.IsSanctum(c) && !lit[c] {
					lit[c] = true
					newly = append(newly, c)
				}
				for j, q := range ps {
					if j == cur || !q.alive || q.pos != c {
						continue
					}
					dmg, mult, crit := Roll(rng, def.Damage, p.luck)
					q.health -= dmg
					dead := q.health <= 0
					if dead {
						q.health, q.alive = 0, false
					}
					hits = append(hits, HitRecord{PlayerID: id(j), Damage: dmg, Critical: crit, Mult: mult, Health: q.health, Dead: dead})
				}
			}
			actions = append(actions, ActionRecord{Turn: turn, PlayerID: id(cur), From: from, To: p.pos, Skill: a.Skill, Target: a.Target, Hits: hits, Lit: newly})
			played = true
			break
		}
		if !played {
			actions = append(actions, ActionRecord{Turn: turn, PlayerID: id(cur), From: p.pos, To: p.pos, Target: Cell{-1, -1}, Skipped: true})
		}
	}
	best, winner := -1, -1
	for i, p := range ps {
		if !p.alive {
			continue
		}
		switch {
		case p.health > best:
			best, winner = p.health, i
		case p.health == best:
			winner = -1
		}
	}
	return winner
}

func botGames(def int) int {
	if v, err := strconv.Atoi(os.Getenv("BOT_GAMES")); err == nil && v > 0 {
		return v
	}
	return def
}

// duelScore plays games of two levels, taking turns to go first, and returns
// how many the first level won, how many the second won and the draws.
func duelScore(a, b, games int, params map[int]BotParams) (wa, wb, draws int) {
	for g := 0; g < games; g++ {
		rng := rand.New(rand.NewSource(int64(1000 + g)))
		levels := []int{a, b}
		first := g%2 == 0
		if !first {
			levels = []int{b, a}
		}
		w := simGame(rng, levels, params, 80)
		switch {
		case w < 0:
			draws++
		case (w == 0) == first:
			wa++
		default:
			wb++
		}
	}
	return
}

func TestBotTournament(t *testing.T) {
	games := botGames(120)
	params := DefaultBotParams()
	t.Logf("two characters, %d games per pair (turns: 80, the first player alternates)", games)
	score := map[[2]int][3]int{}
	for a := 1; a <= BotLevels; a++ {
		for b := a + 1; b <= BotLevels; b++ {
			wa, wb, d := duelScore(a, b, games, params)
			score[[2]int{a, b}] = [3]int{wa, wb, d}
			t.Logf("level %d - level %d: %d wins - %d wins, %d draws", a, b, wa, wb, d)
		}
	}
	// A higher level must beat a lower one more often than it loses to it.
	for pair, s := range score {
		if s[1] <= s[0] {
			t.Errorf("level %d does not beat level %d: %v", pair[1], pair[0], s)
		}
	}

	// Free for all: one bot of every level on the board of four.
	wins := map[int]int{}
	ffa := games
	for g := 0; g < ffa; g++ {
		rng := rand.New(rand.NewSource(int64(5000 + g)))
		levels := []int{1, 2, 3, 4}
		rng.Shuffle(4, func(i, j int) { levels[i], levels[j] = levels[j], levels[i] })
		if w := simGame(rng, levels, params, 120); w >= 0 {
			wins[levels[w]]++
		}
	}
	t.Logf("four characters, one of every level, %d games: wins by level %v", ffa, wins)
}
