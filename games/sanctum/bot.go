package sanctum

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"time"

	"github.com/lemigeo/go-socket/internal/pb"
)

// Bots fill a room that did not get its players (see BotConfig). A bot is a
// player of the room that is played by the server: it takes its turns with the
// same rules and the same checks as a client (room.onAct).
//
// A bot only knows what the clients know. Where the characters stand is secret,
// so a bot works out where an opponent may stand from the actions everybody
// saw: which skill an opponent used, who was hit, which sanctums lit up, and
// the fact that a character moves one cell at most per turn. The levels differ
// in how much of that history they use (see BotParams). The notes on every
// level are in BOTS.md.

// BotLevels is the number of bot levels; the levels are 1 to BotLevels.
const BotLevels = 4

// BotScope is whom a bot keeps track of.
type BotScope uint8

const (
	ScopeLast BotScope = iota + 1 // the player that acted just before the bot
	ScopeTwo                      // two opponents: the one that hit the bot last, the previous player, then the others in turn order
	ScopeAll                      // every opponent that is alive
)

// BotParams is what makes a level. The values of the levels were chosen with
// the tournament test (bot_sim_test.go) and can be changed through
// BotConfig.Params.
type BotParams struct {
	// History is how many of an opponent's latest actions the bot uses to work
	// out where that opponent stands.
	History int
	Scope   BotScope
	// Risk weighs the damage the bot expects to take in the opponents' next
	// turns against the damage it expects to deal. 0 is a bot that only attacks.
	Risk float64
	// Aim is how likely an opponent that could reach the bot's cell is to aim
	// at it (the opponents do not know where the bot is).
	Aim float64
	// Smooth is added to the count of every skill an opponent used in its
	// history, so a skill that was not seen is not ruled out.
	Smooth float64
	// Mistake is the chance that a turn is played at random.
	Mistake float64
	// Slack is how much a position that does not fit an action still counts
	// (1 = the action says nothing, 0 = the position is ruled out). A little
	// is kept so the estimate cannot be emptied by one wrong guess.
	Slack float64
}

// DefaultBotParams returns the settings of the four levels, keyed by level.
func DefaultBotParams() map[int]BotParams {
	return map[int]BotParams{
		1: {History: 1, Scope: ScopeLast, Risk: 0, Aim: 0, Smooth: 1, Mistake: 0.25, Slack: 0.02},
		2: {History: 3, Scope: ScopeTwo, Risk: 0.5, Aim: 0.5, Smooth: 0.5, Mistake: 0.15, Slack: 0.02},
		3: {History: 3, Scope: ScopeAll, Risk: 0.6, Aim: 0.5, Smooth: 0.5, Mistake: 0.10, Slack: 0.02},
		4: {History: 6, Scope: ScopeAll, Risk: 0.7, Aim: 0.5, Smooth: 0.5, Mistake: 0.05, Slack: 0.02},
	}
}

// BotPicker chooses the levels of the bots that fill a room. humans are the
// characters that are in the room, n is how many bots are needed. It returns
// one level (1 to BotLevels) per bot; a wrong length is padded with level 1 and
// a wrong level becomes level 1.
//
// This is where the player's experience will decide which bots a room gets.
// The characters have no experience yet, so FirstLevelBots is the default.
type BotPicker func(humans []Character, n int) []int

// FirstLevelBots gives every bot level 1.
func FirstLevelBots(_ []Character, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = 1
	}
	return out
}

// BotConfig makes bots join rooms that are not full. The zero value turns
// bots off.
type BotConfig struct {
	// Wait is how long after the room was made the bots come, when there are
	// seats left. 0 (or less) turns bots off.
	Wait time.Duration
	// Fill is the number of characters the room is filled up to, bots
	// included. 0 fills the room up to the number of players it holds.
	Fill int
	// Think is how long a bot waits before it plays its turn, so the clients
	// can follow the game (1s). It is never more than half a turn.
	Think time.Duration
	// Pick chooses the levels (FirstLevelBots).
	Pick BotPicker
	// Params replaces the settings of the levels it names.
	Params map[int]BotParams
}

func (c BotConfig) enabled() bool { return c.Wait > 0 }

func (c BotConfig) validate() error {
	if c.Fill < 0 {
		return fmt.Errorf("sanctum: the bot fill must not be negative (got %d)", c.Fill)
	}
	for lvl, p := range c.Params {
		if lvl < 1 || lvl > BotLevels {
			return fmt.Errorf("sanctum: bot level %d does not exist", lvl)
		}
		if p.History < 0 || p.Scope < ScopeLast || p.Scope > ScopeAll || p.Mistake < 0 || p.Mistake > 1 || p.Slack < 0 || p.Slack > 1 || p.Risk < 0 || p.Aim < 0 || p.Smooth < 0 {
			return fmt.Errorf("sanctum: bad settings for bot level %d", lvl)
		}
	}
	return nil
}

func (c BotConfig) params(level int) BotParams {
	if p, ok := c.Params[level]; ok {
		return p
	}
	return DefaultBotParams()[level]
}

func (c BotConfig) levels(humans []Character, n int) []int {
	pick := c.Pick
	if pick == nil {
		pick = FirstLevelBots
	}
	got := pick(humans, n)
	out := make([]int, n)
	for i := range out {
		out[i] = 1
		if i < len(got) && got[i] >= 1 && got[i] <= BotLevels {
			out[i] = got[i]
		}
	}
	return out
}

// ---- What a bot knows ----

// botSeat is a character as the bot sees the table.
type botSeat struct {
	ID     string
	Pos    Cell // for the bot itself only
	Start  Cell // where it was placed (the bot itself only)
	Health int
	Alive  bool
	CD     [4]int // the bot's own cooldowns only
}

// botAct is one action of an opponent as the clients saw it: no position, no
// target of a Smite.
type botAct struct {
	Skill   Skill
	Skipped bool
	HitMe   bool
	Lit     []Cell // the sanctums that lit up with it
	Me      Cell   // where the bot stood when it happened
}

type botOpp struct {
	ID     string
	Health int
	Alive  bool
	Acts   []botAct // every action of the opponent in the game, oldest first
}

type botView struct {
	Board  *Board
	MeID   string
	Me     Cell
	CD     [4]int
	Opps   []*botOpp
	Prev   string // the opponent whose action came last
	HitMe  string // the opponent that hit the bot last
	free   []Cell
	oppIdx map[string]*botOpp
}

// newBotView collects what the bot with seats[me] may use. The bot's own
// moves are in actions too, which is how it knows where it stood at the time of
// every action of the others.
func newBotView(b *Board, seats []botSeat, me int, actions []ActionRecord) *botView {
	m := seats[me]
	v := &botView{Board: b, MeID: m.ID, Me: m.Pos, CD: m.CD, free: b.FreeCells(), oppIdx: map[string]*botOpp{}}
	for i, s := range seats {
		if i == me {
			continue
		}
		o := &botOpp{ID: s.ID, Health: s.Health, Alive: s.Alive}
		v.Opps = append(v.Opps, o)
		v.oppIdx[s.ID] = o
	}
	cell := m.Start
	for _, a := range actions {
		if a.PlayerID == m.ID {
			cell = a.To
			continue
		}
		o := v.oppIdx[a.PlayerID]
		if o == nil {
			continue
		}
		act := botAct{Skill: a.Skill, Skipped: a.Skipped, Lit: a.Lit, Me: cell}
		for _, h := range a.Hits {
			if h.PlayerID == m.ID {
				act.HitMe = true
			}
		}
		o.Acts = append(o.Acts, act)
		v.Prev = a.PlayerID
		if act.HitMe {
			v.HitMe = a.PlayerID
		}
	}
	return v
}

// ---- Where an opponent may stand ----

// belief is a chance for every cell of the board (index y*Size+x) that an
// opponent stands there; it adds up to 1.
type belief []float64

func (v *botView) sum(b belief) float64 {
	s := 0.0
	for _, x := range b {
		s += x
	}
	return s
}

// uniform is a belief with the same chance on every cell a character may stand
// on, except the bot's own.
func (v *botView) uniform() belief {
	b := make(belief, v.Board.Size*v.Board.Size)
	for _, c := range v.free {
		if c != v.Me {
			b[v.Board.idx(c)] = 1
		}
	}
	return v.normalize(b)
}

// normalize scales b to 1; a belief with no chance left becomes uniform.
func (v *botView) normalize(b belief) belief {
	s := v.sum(b)
	if s <= 0 {
		for _, c := range v.free {
			b[v.Board.idx(c)] = 1
		}
		s = v.sum(b)
	}
	for i := range b {
		b[i] /= s
	}
	return b
}

var steps = []Cell{{1, 0}, {-1, 0}, {0, 1}, {0, -1}}

// diffuse is the opponent's move: it stays or goes one cell (in the directions
// the fences and mountains allow), each as likely as the other.
func (v *botView) diffuse(b belief) belief {
	out := make(belief, len(b))
	for y := 0; y < v.Board.Size; y++ {
		for x := 0; x < v.Board.Size; x++ {
			w := b[y*v.Board.Size+x]
			if w == 0 {
				continue
			}
			from := Cell{x, y}
			to := []Cell{from}
			for _, d := range steps {
				if n := (Cell{x + d.X, y + d.Y}); v.Board.CanMove(from, n) {
					to = append(to, n)
				}
			}
			share := w / float64(len(to))
			for _, c := range to {
				out[v.Board.idx(c)] += share
			}
		}
	}
	return out
}

// covers reports whether a Strike or a Diagonal used from from reaches to.
func covers(s Skill, from, to Cell) bool {
	dx, dy := to.X-from.X, to.Y-from.Y
	switch s {
	case Strike:
		return (dx != 0 || dy != 0) && abs(dx) <= 1 && abs(dy) <= 1
	case Diagonal:
		return dx != 0 && abs(dx) == abs(dy)
	}
	return false
}

// observe updates b with one action of the opponent: it moved (one cell at
// most) and used a skill. A Strike or a Diagonal says something about where it
// stood: it reached the bot exactly when the bot was hit, and it reached the
// sanctums that lit up. A Smite names its cell, not the place it was used
// from, so it says nothing; a skipped turn means the opponent did not move.
func (v *botView) observe(b belief, a botAct, slack float64) belief {
	if a.Skipped {
		return b
	}
	b = v.diffuse(b)
	if a.Skill == Strike || a.Skill == Diagonal {
		for y := 0; y < v.Board.Size; y++ {
			for x := 0; x < v.Board.Size; x++ {
				i := y*v.Board.Size + x
				if b[i] == 0 {
					continue
				}
				from := Cell{x, y}
				fits := covers(a.Skill, from, a.Me) == a.HitMe
				for _, k := range a.Lit {
					if !covers(a.Skill, from, k) {
						fits = false
					}
				}
				if !fits {
					b[i] *= slack
				}
			}
		}
	}
	return v.normalize(b)
}

// beliefOf is where the opponent may stand now, from its last history actions.
func (v *botView) beliefOf(o *botOpp, history int, slack float64) belief {
	acts := o.Acts
	if history < len(acts) {
		acts = acts[len(acts)-history:]
	}
	b := v.uniform()
	for _, a := range acts {
		b = v.observe(b, a, slack)
	}
	b[v.Board.idx(v.Me)] = 0 // it cannot stand where the bot stands
	return v.normalize(b)
}

// readyNext tells which skills the opponent can use in its next turn, from the
// skills it used in the game so far (the cooldowns run turn by turn).
func (o *botOpp) readyNext() [4]bool {
	var cd [4]int
	for _, a := range o.Acts {
		for _, s := range Skills {
			if cd[s] > 0 {
				cd[s]--
			}
		}
		if !a.Skipped {
			if d, ok := Def(a.Skill); ok {
				cd[a.Skill] = d.Cooldown
			}
		}
	}
	var ready [4]bool
	for _, s := range Skills {
		ready[s] = cd[s] <= 1 // it runs down one more at the start of the turn
	}
	return ready
}

// ---- The decision ----

// botAction is a move and a skill; Target matters for Smite only.
type botAction struct {
	Move   Cell
	Skill  Skill
	Target Cell
	Score  float64
}

func (v *botView) tracked(p BotParams) ([]*botOpp, int) {
	var alive []*botOpp
	for _, o := range v.Opps {
		if o.Alive {
			alive = append(alive, o)
		}
	}
	var out []*botOpp
	switch p.Scope {
	case ScopeLast:
		if o := v.oppIdx[v.Prev]; o != nil && o.Alive {
			out = []*botOpp{o}
		}
	case ScopeTwo:
		seen := map[string]bool{}
		add := func(o *botOpp) {
			if o != nil && o.Alive && !seen[o.ID] && len(out) < 2 {
				seen[o.ID] = true
				out = append(out, o)
			}
		}
		add(v.oppIdx[v.HitMe])
		add(v.oppIdx[v.Prev])
		for _, o := range alive {
			add(o)
		}
	default:
		out = alive
	}
	if len(out) == 0 {
		return alive, 0 // nothing to go by: search the whole board
	}
	return out, p.History
}

// plan lists the actions the bot can take, the best first. luck is the bot's
// chance of a critical hit in 1/1000.
func (v *botView) plan(p BotParams, luck int, rng *rand.Rand) []botAction {
	track, history := v.tracked(p)
	bel := make([]belief, len(track))
	for i, o := range track {
		bel[i] = v.beliefOf(o, history, p.Slack)
	}
	crit := 1 + 0.75*float64(luck)/1000

	moves := []Cell{v.Me}
	for _, d := range steps {
		if n := (Cell{v.Me.X + d.X, v.Me.Y + d.Y}); v.Board.CanMove(v.Me, n) {
			moves = append(moves, n)
		}
	}
	risk := map[Cell]float64{}
	if p.Risk > 0 {
		for _, m := range moves {
			risk[m] = v.risk(track, bel, m, p)
		}
	}

	var out []botAction
	for _, m := range moves {
		for _, s := range Skills {
			if v.CD[s] > 0 {
				continue
			}
			def, _ := Def(s)
			if s != Smite {
				out = append(out, botAction{Move: m, Skill: s, Target: Cell{-1, -1}, Score: v.gain(track, bel, s, m, Cell{-1, -1}, def.Damage, crit) - p.Risk*risk[m]})
				continue
			}
			for _, t := range v.free {
				if t != m {
					out = append(out, botAction{Move: m, Skill: s, Target: t, Score: v.gain(track, bel, s, m, t, def.Damage, crit) - p.Risk*risk[m]})
				}
			}
		}
	}
	for i := range out {
		out[i].Score += rng.Float64() * 1e-3 // ties are broken at random
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if len(out) > 60 {
		out = out[:60]
	}
	if len(out) > 1 && rng.Float64() < p.Mistake {
		i := rng.Intn(len(out))
		out[0], out[i] = out[i], out[0]
	}
	return out
}

// gain is the damage the bot expects to deal: for every opponent it tracks,
// the chance that it stands in the skill's area times the damage (never more
// than the opponent's health).
func (v *botView) gain(track []*botOpp, bel []belief, s Skill, from, target Cell, dmg int, crit float64) float64 {
	area := v.Board.Area(s, from, target)
	g := 0.0
	for i, o := range track {
		mass := 0.0
		for _, c := range area {
			mass += bel[i][v.Board.idx(c)]
		}
		g += math.Min(float64(dmg)*crit, float64(o.Health)) * mass
	}
	return g
}

// risk is the damage the bot expects to take at cell m in the opponents' next
// turns: where an opponent may stand after its move, how likely it uses each
// skill that is ready (from the skills it used in its history), and the chance
// that it aims at m.
func (v *botView) risk(track []*botOpp, bel []belief, m Cell, p BotParams) float64 {
	total := 0.0
	for i, o := range track {
		ready := o.readyNext()
		var count [4]float64
		acts := o.Acts
		if p.History < len(acts) {
			acts = acts[len(acts)-p.History:]
		}
		for _, a := range acts {
			if !a.Skipped {
				count[a.Skill]++
			}
		}
		var w [4]float64
		sum := 0.0
		for _, s := range Skills {
			if ready[s] {
				w[s] = count[s] + p.Smooth
				sum += w[s]
			}
		}
		if sum == 0 {
			continue
		}
		next := v.diffuse(bel[i])
		for _, s := range Skills {
			if w[s] == 0 {
				continue
			}
			def, _ := Def(s)
			reach := 0.0
			if s == Smite {
				reach = 1 / float64(len(v.free))
			} else {
				for y := 0; y < v.Board.Size; y++ {
					for x := 0; x < v.Board.Size; x++ {
						if covers(s, Cell{x, y}, m) {
							reach += next[y*v.Board.Size+x]
						}
					}
				}
			}
			total += p.Aim * (w[s] / sum) * float64(def.Damage) * reach
		}
	}
	return total
}

// ---- Bots in a room ----

// botBrain is what a bot player carries.
type botBrain struct {
	level  int
	params BotParams
}

func (r *room) botThink() time.Duration {
	d := r.cfg.Bot.Think
	if d <= 0 {
		d = time.Second
	}
	if max := r.cfg.TurnTime / 2; r.cfg.TurnTime > 0 && d > max {
		d = max
	}
	return d
}

// botFillTarget is the number of characters a room is filled up to.
func (r *room) botFillTarget() int {
	n := r.env.MaxPlayers()
	if n > MaxPlayers {
		n = MaxPlayers
	}
	if f := r.cfg.Bot.Fill; f > 0 && f < n {
		n = f
	}
	return n
}

// tickWaiting is the wait of the room. Without bots it is the wait for the
// creator: at the end of WaitTime the game starts when there are enough
// characters, else the room ends. With bots the room that has seats left at
// BotConfig.Wait after it was made is filled up with bots and the game starts;
// until then a room with too few characters keeps waiting.
func (r *room) tickWaiting(now time.Time) {
	if r.cfg.Bot.enabled() && !now.Before(r.created.Add(r.cfg.Bot.Wait)) {
		r.fillWithBots()
		return
	}
	if !now.Before(r.deadline) {
		if r.loadedCount() >= MinPlayers {
			r.start()
			return
		}
		if !r.cfg.Bot.enabled() {
			r.finish(pb.SanctumEndReason_SANCTUM_END_NOT_ENOUGH_PLAYERS)
		}
	}
}

// fillWithBots adds bots for the seats that are empty and starts the game.
// A room with nobody in it ends; so does one whose characters cannot be
// loaded in time.
func (r *room) fillWithBots() {
	var humans []Character
	for _, p := range r.players {
		if p.loaded {
			humans = append(humans, p.ch)
		}
	}
	if len(humans) == 0 {
		r.finish(pb.SanctumEndReason_SANCTUM_END_NOT_ENOUGH_PLAYERS)
		return
	}
	n := r.botFillTarget() - len(humans)
	if len(humans)+n < MinPlayers {
		n = MinPlayers - len(humans)
	}
	if n < 0 {
		n = 0
	}
	for i, level := range r.cfg.Bot.levels(humans, n) {
		r.bots++
		r.players = append(r.players, &player{
			id:     fmt.Sprintf("bot-%d", r.bots),
			bot:    &botBrain{level: level, params: r.cfg.Bot.params(level)},
			loaded: true, alive: true,
			ch:     Character{Nickname: fmt.Sprintf("Bot-L%d-%d", level, i+1), Health: r.cfg.MaxHealth, Luck: r.rollLuck(),
				Shape: (r.bots * 5) % ShapeCount, Face: (r.bots * 3) % FaceCount, Color: (r.bots * 7) % ColorCount},
			health: r.cfg.MaxHealth, max: r.cfg.MaxHealth,
		})
	}
	r.env.Log().Debug("bots join", "bots", n, "humans", len(humans))
	r.start()
}

// placeBots puts the bots on free cells as soon as the map is there.
func (r *room) placeBots() {
	free := r.board.FreeCells()
	r.rng.Shuffle(len(free), func(i, j int) { free[i], free[j] = free[j], free[i] })
	for _, p := range r.players {
		if p.bot == nil || !p.alive || p.placed {
			continue
		}
		for _, c := range free {
			if !r.occupied(c, p) {
				p.pos, p.placed = c, true
				break
			}
		}
	}
}

// botTurn plays the turn of the bot whose turn it is: its plan, best first,
// goes through the same checks as a client's request, and the first action that
// is allowed is played. A bot with no skill ready (or no allowed action) skips.
func (r *room) botTurn(now time.Time) {
	p := r.players[r.cur]
	seats := make([]botSeat, len(r.players))
	me := 0
	for i, q := range r.players {
		seats[i] = botSeat{ID: q.id, Health: q.health, Alive: q.alive}
		if q == p {
			me = i
			seats[i].Pos, seats[i].Start, seats[i].CD = q.pos, q.start, q.cd
		}
	}
	v := newBotView(r.board, seats, me, r.actions)
	for _, a := range v.plan(p.bot.params, p.ch.Luck, r.rng) {
		req := &pb.SanctumActReq{Move: a.Move.pb(), Skill: a.Skill, Target: a.Target.pb()}
		if r.onAct(p, req) == nil {
			return
		}
	}
	r.skipTurn(now)
}
