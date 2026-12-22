package sanctum

import (
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
	"github.com/lemigeo/go-socket/internal/pb"
)

func openBoard(size int) *Board { return newBoard(size) }

func oneOpponent(b *Board, me Cell, acts ...botAct) *botView {
	seats := []botSeat{{ID: "me", Pos: me, Start: me, Health: 100, Alive: true}, {ID: "o", Health: 100, Alive: true}}
	v := newBotView(b, seats, 0, nil)
	v.Opps[0].Acts = acts
	v.Prev = "o"
	return v
}

func mass(v *botView, b belief, cells ...Cell) (m float64) {
	for _, c := range cells {
		if v.Board.In(c) {
			m += b[v.Board.idx(c)]
		}
	}
	return m
}

func neighbours(c Cell) (out []Cell) {
	for _, d := range eight {
		out = append(out, Cell{c.X + d.X, c.Y + d.Y})
	}
	return
}

func TestAStrikeThatHitUsPutsTheOpponentNextToUs(t *testing.T) {
	me := Cell{2, 2}
	v := oneOpponent(openBoard(5), me, botAct{Skill: Strike, HitMe: true, Me: me})
	b := v.beliefOf(v.Opps[0], 1, 0.02)
	if m := mass(v, b, neighbours(me)...); m < 0.9 {
		t.Fatalf("only %.2f of the chance is on the 8 cells around us", m)
	}
	if b[v.Board.idx(me)] != 0 {
		t.Fatal("the opponent cannot be where we are")
	}
}

func TestAMissedStrikeRulesOutTheCellsAroundUs(t *testing.T) {
	me := Cell{2, 2}
	v := oneOpponent(openBoard(5), me, botAct{Skill: Strike, Me: me})
	b := v.beliefOf(v.Opps[0], 1, 0.02)
	if m := mass(v, b, neighbours(me)...); m > 0.1 {
		t.Fatalf("%.2f of the chance is on the cells the Strike would have hit", m)
	}
}

func TestLitSanctumsTellWhereADiagonalWasUsedFrom(t *testing.T) {
	bd := openBoard(5)
	bd.sanctum[bd.idx(Cell{3, 3})] = true
	v := oneOpponent(bd, Cell{0, 4}, botAct{Skill: Diagonal, Me: Cell{0, 4}, Lit: []Cell{{3, 3}}})
	b := v.beliefOf(v.Opps[0], 1, 0.02)
	// On the diagonals through (3,3): (2,2) (1,1) (0,0) (4,4) and (2,4) (4,2).
	if m := mass(v, b, Cell{2, 2}, Cell{1, 1}, Cell{0, 0}, Cell{4, 4}, Cell{2, 4}, Cell{4, 2}); m < 0.8 {
		t.Fatalf("only %.2f of the chance is on the diagonals of the sanctum", m)
	}
}

func TestMoreHistoryNarrowsTheEstimate(t *testing.T) {
	// On a board of 7 x 7: the opponent hit us at (1,1) with a Strike, so it
	// stood next to (1,1); later it missed us at (6,6). The last action alone
	// only says it was not next to (6,6); both together say it is still in the
	// corner of (1,1), since it moves one cell per turn.
	acts := []botAct{
		{Skill: Strike, HitMe: true, Me: Cell{1, 1}},
		{Skill: Strike, Me: Cell{6, 6}},
	}
	v := oneOpponent(openBoard(7), Cell{6, 6}, acts...)
	corner := []Cell{}
	for x := 0; x <= 3; x++ {
		for y := 0; y <= 3; y++ {
			corner = append(corner, Cell{x, y})
		}
	}
	one := mass(v, v.beliefOf(v.Opps[0], 1, 0.02), corner...)
	two := mass(v, v.beliefOf(v.Opps[0], 2, 0.02), corner...)
	if two <= one || two < 0.9 {
		t.Fatalf("chance in the corner: %.2f with one action, %.2f with two", one, two)
	}
}

func TestTheNextSkillsOfAnOpponentFollowFromItsHistory(t *testing.T) {
	o := &botOpp{}
	if r := o.readyNext(); !r[Strike] || !r[Diagonal] || !r[Smite] {
		t.Fatalf("a fresh opponent has all skills: %v", r)
	}
	o.Acts = []botAct{{Skill: Strike}}
	if r := o.readyNext(); r[Strike] || !r[Diagonal] || !r[Smite] {
		t.Fatalf("after a Strike: %v", r)
	}
	o.Acts = []botAct{{Skill: Strike}, {Skill: Smite}}
	if r := o.readyNext(); !r[Strike] || !r[Diagonal] || r[Smite] {
		t.Fatalf("Strike then Smite: %v", r)
	}
	o.Acts = []botAct{{Skill: Strike}, {Skipped: true}}
	if r := o.readyNext(); !r[Strike] {
		t.Fatalf("a skipped turn still counts down: %v", r)
	}
}

func TestALevelOneBotAnswersThePreviousAttack(t *testing.T) {
	me := Cell{2, 2}
	v := oneOpponent(openBoard(5), me, botAct{Skill: Strike, HitMe: true, Me: me})
	p := DefaultBotParams()[1]
	p.Mistake = 0
	best := v.plan(p, 0, rand.New(rand.NewSource(1)))[0]
	// The attacker is on one of the 8 cells around us: a Strike from where we
	// stand reaches all of them.
	if best.Skill != Strike || best.Move != me {
		t.Fatalf("the bot played %+v", best)
	}
}

func TestABotThatCanBeReachedMovesAwayFromTheOpponent(t *testing.T) {
	me := Cell{2, 2}
	v := oneOpponent(openBoard(5), me)
	bel := []belief{make(belief, 25)}
	bel[0][v.Board.idx(Cell{1, 2})] = 1
	p := DefaultBotParams()[3]
	near, far := v.risk(v.Opps, bel, me, p), v.risk(v.Opps, bel, Cell{4, 4}, p)
	if near <= far {
		t.Fatalf("risk next to the opponent %.2f, far from it %.2f", near, far)
	}
}

func TestEveryLevelAlwaysHasAnAction(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for lvl, p := range DefaultBotParams() {
		v := oneOpponent(GenerateBoard(rng, 2), Cell{0, 0})
		for _, c := range v.free {
			v.Me = c
			break
		}
		if got := v.plan(p, 100, rng); len(got) == 0 {
			t.Fatalf("level %d has no action", lvl)
		}
		v.CD = [4]int{0, 2, 4, 5}
		if got := v.plan(p, 100, rng); len(got) != 0 {
			t.Fatalf("level %d plans with every skill cooling down", lvl)
		}
	}
}

func TestBotConfigChecksItsSettings(t *testing.T) {
	if err := (BotConfig{Fill: -1}).validate(); err == nil {
		t.Fatal("a negative fill was accepted")
	}
	if err := (BotConfig{Params: map[int]BotParams{9: {}}}).validate(); err == nil {
		t.Fatal("level 9 was accepted")
	}
	bad := DefaultBotParams()[1]
	bad.Mistake = 2
	if err := (BotConfig{Params: map[int]BotParams{1: bad}}).validate(); err == nil {
		t.Fatal("a mistake rate of 2 was accepted")
	}
	if err := (BotConfig{Wait: time.Minute, Params: DefaultBotParams()}).validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Config{Bot: BotConfig{Fill: -1}}).Validate(); err == nil {
		t.Fatal("Config.Validate ignores the bot settings")
	}
}

func TestBotLevelsAreChosenByThePicker(t *testing.T) {
	c := BotConfig{}
	if got := c.levels(nil, 3); len(got) != 3 || got[0] != 1 || got[1] != 1 || got[2] != 1 {
		t.Fatalf("default: %v", got)
	}
	c.Pick = func(_ []Character, n int) []int { return []int{4, 9} } // too short, and a level that does not exist
	if got := c.levels(nil, 3); got[0] != 4 || got[1] != 1 || got[2] != 1 {
		t.Fatalf("picked: %v", got)
	}
}

func TestLevelTwoTracksTwoOpponents(t *testing.T) {
	seats := []botSeat{{ID: "me", Pos: Cell{0, 0}, Alive: true}, {ID: "a", Alive: true}, {ID: "b", Alive: true}, {ID: "c", Alive: true}}
	v := newBotView(openBoard(7), seats, 0, nil)
	v.HitMe, v.Prev = "c", "a"
	got, hist := v.tracked(DefaultBotParams()[2])
	if len(got) != 2 || got[0].ID != "c" || got[1].ID != "a" || hist != 3 {
		t.Fatalf("tracked %v (history %d)", got, hist)
	}
	v.HitMe, v.Prev = "", ""
	if got, _ := v.tracked(DefaultBotParams()[2]); len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("without a history it is the first two: %v", got)
	}
	v.Opps[0].Alive, v.Opps[1].Alive = false, false
	if got, _ := v.tracked(DefaultBotParams()[2]); len(got) != 1 || got[0].ID != "c" {
		t.Fatalf("one left: %v", got)
	}
}

func TestTheLevelsGrowInWhatTheyUse(t *testing.T) {
	p := DefaultBotParams()
	if p[1].History != 1 || p[2].History != 3 || p[3].History != 3 || p[4].History != 6 {
		t.Fatalf("history: %v %v %v %v", p[1].History, p[2].History, p[3].History, p[4].History)
	}
	if p[1].Scope != ScopeLast || p[2].Scope != ScopeTwo || p[3].Scope != ScopeAll || p[4].Scope != ScopeAll {
		t.Fatal("scopes")
	}
}

// ---- bots in a room ----

func botConfig(s *Memory) Config {
	cfg := fastConfig(s)
	cfg.WaitTime = 200 * time.Millisecond
	cfg.PlaceTime = 300 * time.Millisecond
	cfg.TurnTime = 200 * time.Millisecond
	cfg.GameTime = 3 * time.Second
	cfg.Bot = BotConfig{Wait: 600 * time.Millisecond, Fill: 3, Think: 10 * time.Millisecond}
	return cfg
}

func TestBotsFillARoomThatDidNotGetItsPlayers(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	ts := newTestServer(t, botConfig(s))
	if st := ts.createRoom("30", "alice", "alice", "bob"); st != link.CreateOK {
		t.Fatal(st)
	}
	alice := ts.enter(1, "alice")

	// Bob never comes. The wait of the creator ends at 200 ms, but the bots
	// only come at 600 ms: until then the room waits.
	var rn pb.SanctumRoomNoti
	alice.wait(pb.MsgSanctumRoomNoti, &rn)
	started := time.Now()
	for rn.Phase != pb.SanctumPhase_SANCTUM_PLACING {
		alice.wait(pb.MsgSanctumRoomNoti, &rn)
	}
	if time.Since(started) < 300*time.Millisecond {
		t.Fatalf("the bots came after %v", time.Since(started))
	}
	if len(rn.Characters) != 3 {
		t.Fatalf("characters: %+v", &rn)
	}
	bots := 0
	for _, c := range rn.Characters {
		if strings.HasPrefix(c.PlayerId, "bot-") {
			bots++
			if !strings.HasPrefix(c.Nickname, "Bot-L1-") || c.Health != 100 {
				t.Fatalf("a bot: %+v", c)
			}
		}
	}
	if bots != 2 {
		t.Fatalf("%d bots: %+v", bots, &rn)
	}

	var end pb.SanctumEndNoti
	if !alice.waitFor(pb.MsgSanctumEndNoti, &end, 10*time.Second) {
		t.Fatal("the game did not end")
	}
	if len(end.Results) != 3 {
		t.Fatalf("results: %+v", &end)
	}
	for _, r := range end.Results {
		if strings.HasPrefix(r.PlayerId, "bot-") && (r.Reward != 0 || r.Money != 0) {
			t.Fatalf("a bot was paid: %+v", r)
		}
	}
	ts.waitRoomsClosed()

	deadline := time.Now().Add(2 * time.Second)
	for len(s.Games()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	games := s.Games()
	if len(games) != 1 || len(games[0].Members) != 1 || games[0].Members[0].PlayerID != "alice" {
		t.Fatalf("stored: %+v", games)
	}
	played := 0
	for _, a := range games[0].Actions {
		if strings.HasPrefix(a.PlayerID, "bot-") && !a.Skipped {
			played++
		}
	}
	if played == 0 {
		t.Fatal("the bots never acted")
	}
}

func TestPeopleThatAreEnoughStartWithoutBots(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	presetCharacter(t, s, "bob", 100, 0)
	cfg := botConfig(s)
	cfg.Bot.Wait = 5 * time.Second
	ts := newTestServer(t, cfg)
	if st := ts.createRoom("31", "alice", "alice", "bob"); st != link.CreateOK {
		t.Fatal(st)
	}
	alice := ts.enter(1, "alice")
	ts.enter(2, "bob")
	var rn pb.SanctumRoomNoti
	for rn.Phase != pb.SanctumPhase_SANCTUM_PLACING {
		alice.wait(pb.MsgSanctumRoomNoti, &rn)
	}
	if len(rn.Characters) != 2 {
		t.Fatalf("a game of two people got %d characters", len(rn.Characters))
	}
}

func TestWithoutBotConfigARoomWithOnePlayerStillEnds(t *testing.T) {
	// The bots are off unless BotConfig.Wait is set: TestWithoutEnoughPlayersTheRoomEnds
	// covers it; here the bots are on but nobody is in the room.
	s := NewMemory()
	ts := newTestServer(t, botConfig(s))
	if st := ts.createRoom("32", "alice", "alice", "bob"); st != link.CreateOK {
		t.Fatal(st)
	}
	ts.waitRoomsClosed()
	if len(s.Games()) != 0 {
		t.Fatal("a game that never began was stored")
	}
}

func TestTheGameEndsWhenTheLastPersonLeavesABotGame(t *testing.T) {
	s := NewMemory()
	presetCharacter(t, s, "alice", 100, 0)
	cfg := botConfig(s)
	cfg.GameTime = 30 * time.Second
	ts := newTestServer(t, cfg)
	if st := ts.createRoom("33", "alice", "alice", "bob"); st != link.CreateOK {
		t.Fatal(st)
	}
	alice := ts.enter(1, "alice")
	alice.wait(pb.MsgSanctumTurnNoti, nil)
	ts.write(link.Frame{Kind: link.KindDisconnect, Session: 1})
	ts.waitRoomsClosed() // not 30 s later
	deadline := time.Now().Add(2 * time.Second)
	for len(s.Games()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	games := s.Games()
	if len(games) != 1 || games[0].Reason != int(pb.SanctumEndReason_SANCTUM_END_ABANDONED) {
		t.Fatalf("stored: %+v", games)
	}
}
