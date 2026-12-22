package sanctum

import (
	"context"
	"math/rand"
	"time"

	"github.com/lemigeo/go-socket/internal/gamehost"
	"github.com/lemigeo/go-socket/internal/pb"
)

// The rooms' phases. Clients only see the first, third, fourth and last: the
// starting phase (the map exists, the database is asked about it) is part of
// the wait for them.
type phase uint8

const (
	phWaiting  phase = iota // characters come in; the creator may start
	phStarting              // the map is made and looked up in the database
	phPlacing               // the characters choose their start cells
	phPlaying               // turns
	phEnded
)

type player struct {
	sess   *gamehost.Session // nil for a bot
	id     string            // the player ID; a bot has "bot-N"
	bot    *botBrain         // set for a bot
	loaded bool              // the character is read from the store (a bot's is made)
	ch     Character

	health int
	max    int
	pos    Cell
	start  Cell // where it was placed
	placed bool
	alive  bool
	left   bool // gone from the room; counts as dead
	cd     [4]int
}

type room struct {
	cfg *Config
	env *gamehost.RoomEnv
	rng *rand.Rand

	phase    phase
	deadline time.Time // end of the waiting and the placing phase
	players  []*player // in join order, which is the turn order once the game starts

	board *Board
	mapID uint64

	cur          int // index of the character whose turn it is
	turn         int
	turnDeadline time.Time
	startedAt    time.Time
	gameDeadline time.Time
	lit          map[Cell]bool
	litOrder     []Cell
	actions      []ActionRecord

	created time.Time // when the room was made; the bots come BotConfig.Wait after it
	bots    int       // how many bots are in the room
	botAt   time.Time // when the bot whose turn it is plays
}

func newRoom(cfg *Config, env *gamehost.RoomEnv, rng *rand.Rand) *room {
	now := time.Now()
	return &room{cfg: cfg, env: env, rng: rng, deadline: now.Add(cfg.WaitTime), created: now, lit: map[Cell]bool{}, cur: -1}
}

func (r *room) now() time.Time { return time.Now() }

func (r *room) find(s *gamehost.Session) *player {
	for _, p := range r.players {
		if p.sess == s {
			return p
		}
	}
	return nil
}

func (r *room) alive() (n int) {
	for _, p := range r.players {
		if p.alive {
			n++
		}
	}
	return n
}

func (r *room) ownerID() string {
	if o := r.env.Owner(); o != "" {
		return o
	}
	for _, p := range r.players {
		if p.loaded && p.bot == nil {
			return p.id
		}
	}
	return ""
}

// send gives a message to the player; a bot does not read messages.
func (p *player) send(id uint16, m pb.Message) {
	if p.sess != nil {
		p.sess.Send(id, m)
	}
}

// humansIn counts the players that are people and have not left.
func (r *room) humansIn() (n int) {
	for _, p := range r.players {
		if p.bot == nil && !p.left {
			n++
		}
	}
	return n
}

// ---- Joining and leaving ----

func (r *room) OnJoin(s *gamehost.Session, _ *pb.JoinedRes) {
	if r.phase != phWaiting {
		// A late attendee: the game has begun without them, so what they
		// were charged for entering is given back.
		r.env.EjectUnserved(s)
		return
	}
	p := &player{sess: s, id: s.PlayerID}
	r.players = append(r.players, p)

	def := Character{Nickname: defaultNickname(s.PlayerID), Health: r.cfg.MaxHealth, Luck: r.rollLuck()}
	store := r.cfg.Store
	r.cfg.Run(func(ctx context.Context) {
		ch, err := store.LoadOrCreateCharacter(ctx, s.PlayerID, def)
		r.env.Post(func() { r.characterLoaded(p, ch, err) })
	})
}

func (r *room) rollLuck() int {
	return r.cfg.LuckMin + r.rng.Intn(r.cfg.LuckMax-r.cfg.LuckMin+1)
}

func defaultNickname(playerID string) string {
	n := "player" + playerID
	if len(n) > 24 {
		n = n[:24]
	}
	return gamehost.Sanitize(n, 24)
}

func (r *room) characterLoaded(p *player, ch Character, err error) {
	if r.phase == phEnded || r.index(p) < 0 {
		return // the player left (or the game ended) while the character was read
	}
	if err != nil {
		r.env.Log().Error("cannot load the character", "player", p.sess.PlayerID, "err", err)
		p.sess.Send(pb.MsgErrorRes, &pb.ErrorRes{Code: pb.ErrInternal, Message: "cannot load your character", RequestId: uint32(pb.MsgEnterGameReq)})
		r.env.Eject(p.sess)
		return
	}
	if ch.Health <= 0 {
		ch.Health = r.cfg.MaxHealth
	}
	if r.phase != phWaiting {
		r.env.Eject(p.sess) // the game began while it was loading
		return
	}
	p.ch, p.loaded, p.health, p.max, p.alive = ch, true, ch.Health, ch.Health, true
	r.sendRoomNoti()
}

func (r *room) index(p *player) int {
	for i, q := range r.players {
		if q == p {
			return i
		}
	}
	return -1
}

func (r *room) OnLeave(s *gamehost.Session) {
	p := r.find(s)
	if p == nil || r.phase == phEnded {
		return
	}
	if r.phase == phWaiting {
		r.players = append(r.players[:r.index(p)], r.players[r.index(p)+1:]...)
		r.sendRoomNoti()
		return
	}
	// Somebody that goes in the middle of a game is out of it. Their record
	// stays (the log shows them), but they are dead.
	wasTurn := r.phase == phPlaying && r.cur >= 0 && r.players[r.cur] == p
	p.left, p.alive, p.health = true, false, 0
	r.sendRoomNoti()
	if r.bots > 0 && r.humansIn() == 0 {
		r.finish(pb.SanctumEndReason_SANCTUM_END_ABANDONED) // nobody is left to play with
		return
	}
	switch r.phase {
	case phPlaying:
		if r.alive() <= 1 {
			r.finish(r.endReason())
		} else if wasTurn {
			r.nextTurn()
		}
	case phPlacing:
		if r.activeCount() < MinPlayers {
			r.finish(pb.SanctumEndReason_SANCTUM_END_NOT_ENOUGH_PLAYERS)
		} else if r.allPlaced() {
			r.beginPlay(r.now())
		}
	}
}

func (r *room) allPlaced() bool {
	for _, q := range r.players {
		if q.alive && !q.placed {
			return false
		}
	}
	return true
}

// endReason is why a game with at most one character alive ends.
func (r *room) endReason() pb.SanctumEndReason {
	if r.alive() == 0 {
		return pb.SanctumEndReason_SANCTUM_END_ABANDONED
	}
	return pb.SanctumEndReason_SANCTUM_END_LAST_STANDING
}

// ---- Messages ----

func (r *room) OnMessage(s *gamehost.Session, id uint16, payload []byte) error {
	p := r.find(s)
	if p == nil {
		return gamehost.Fail(pb.ErrNotInRoom, "not in this game")
	}
	switch id {
	case pb.MsgSanctumStartReq:
		return r.onStart(p)
	case pb.MsgSanctumPlaceReq:
		var c pb.Cell
		if err := pb.Unmarshal(payload, &c); err != nil {
			return gamehost.Fail(pb.ErrBadMessage, "malformed payload")
		}
		return r.onPlace(p, cellOf(&c))
	case pb.MsgSanctumActReq:
		var req pb.SanctumActReq
		if err := pb.Unmarshal(payload, &req); err != nil {
			return gamehost.Fail(pb.ErrBadMessage, "malformed payload")
		}
		return r.onAct(p, &req)
	case pb.MsgSanctumLeaveReq:
		return r.onLeaveReq(p)
	case pb.MsgSanctumLookReq:
		var req pb.SanctumCharacter
		if err := pb.Unmarshal(payload, &req); err != nil {
			return gamehost.Fail(pb.ErrBadMessage, "malformed payload")
		}
		return r.onLook(p, int(req.Shape), int(req.Face), int(req.Color))
	}
	return gamehost.Fail(pb.ErrUnknownMessage, "unknown message id "+pb.MsgName(id))
}

// onLook sets the dango look of the player's character. It is allowed while
// the room is waiting, once the character is loaded; the look is stored, so
// later games start with it, and every player is told.
func (r *room) onLook(p *player, shape, face, color int) error {
	switch {
	case r.phase != phWaiting:
		return gamehost.Fail(pb.ErrGameStarted, "the game has already started")
	case !p.loaded:
		return gamehost.Fail(pb.ErrBadMessage, "your character is not ready yet")
	case !ValidLook(shape, face, color):
		return gamehost.Fail(pb.ErrBadMessage, "no such look")
	}
	p.ch.Shape, p.ch.Face, p.ch.Color = shape, face, color
	store := r.cfg.Store
	id := p.id
	r.cfg.Run(func(ctx context.Context) {
		if err := store.SaveLook(ctx, id, shape, face, color); err != nil {
			r.env.Log().Error("cannot save the look", "player", id, "err", err)
		}
	})
	r.sendRoomNoti()
	return nil
}

func (r *room) onStart(p *player) error {
	switch {
	case r.phase != phWaiting:
		return gamehost.Fail(pb.ErrGameStarted, "the game has already started")
	case p.id != r.ownerID():
		return gamehost.Fail(pb.ErrNotRoomOwner, "only the creator can start the game")
	case r.loadedCount() < MinPlayers:
		return gamehost.Fail(pb.ErrBadMessage, "at least 2 players are needed")
	}
	r.start()
	return nil
}

func (r *room) loadedCount() (n int) {
	for _, p := range r.players {
		if p.loaded {
			n++
		}
	}
	return n
}

// onLeaveReq: a character that is out of the game, or any player while the game
// has not begun, may go back to the lobby. Somebody who is still fighting may not.
func (r *room) onLeaveReq(p *player) error {
	if r.phase >= phStarting && r.phase != phEnded && p.alive {
		return gamehost.Fail(pb.ErrGameStarted, "you cannot leave a game you are still in")
	}
	r.env.Eject(p.sess)
	return nil
}

// ---- Tick ----

func (r *room) Tick(now time.Time) {
	switch r.phase {
	case phWaiting:
		r.tickWaiting(now)
	case phPlacing:
		if !now.Before(r.deadline) {
			r.autoPlace()
			r.beginPlay(now)
		}
	case phPlaying:
		switch {
		case !now.Before(r.gameDeadline):
			r.finish(pb.SanctumEndReason_SANCTUM_END_TIME_UP)
		case r.players[r.cur].bot != nil && !now.Before(r.botAt):
			r.botTurn(now)
		case r.cfg.TurnTime > 0 && !now.Before(r.turnDeadline):
			r.skipTurn(now)
		}
	}
}

// ---- Start: map and placing ----

// start ends the wait: the characters that are ready play, the map is made.
func (r *room) start() {
	loaded := r.players[:0:0]
	for _, p := range r.players {
		if p.loaded {
			loaded = append(loaded, p)
		} else {
			r.env.Eject(p.sess)
		}
	}
	if len(loaded) < MinPlayers {
		r.finish(pb.SanctumEndReason_SANCTUM_END_NOT_ENOUGH_PLAYERS)
		return
	}
	r.players = loaded
	r.phase = phStarting
	r.board = GenerateBoard(r.rng, len(loaded))

	// Is there such a map in the database already? If not it is stored. The
	// game goes on without the answer: it only decides the map ID in the logs.
	board, store := r.board, r.cfg.Store
	r.cfg.Run(func(ctx context.Context) {
		id, created, err := store.FindOrSaveMap(ctx, board.Hash(), board.Data())
		r.env.Post(func() { r.mapReady(id, created, err) })
	})
}

func (r *room) mapReady(id uint64, created bool, err error) {
	if r.phase != phStarting {
		return
	}
	if err != nil {
		r.env.Log().Error("cannot store the map", "err", err)
		id = 0
	}
	r.mapID = id
	r.env.Log().Debug("map ready", "map", id, "new", created, "size", r.board.Size)
	r.phase = phPlacing
	r.deadline = r.now().Add(r.cfg.PlaceTime)
	r.placeBots()

	m := r.board.toPB(id)
	m.RemainingMs = r.cfg.PlaceTime.Milliseconds()
	r.env.Broadcast(pb.MsgSanctumMapNoti, m)
	r.sendRoomNoti()
	if r.activeCount() < MinPlayers {
		r.finish(pb.SanctumEndReason_SANCTUM_END_NOT_ENOUGH_PLAYERS)
	}
}

func (r *room) activeCount() (n int) {
	for _, p := range r.players {
		if !p.left {
			n++
		}
	}
	return n
}

func (r *room) onPlace(p *player, c Cell) error {
	if r.phase != phPlacing {
		return gamehost.Fail(pb.ErrBadMessage, "not the time to choose a start cell")
	}
	if !p.alive {
		return gamehost.Fail(pb.ErrBadMessage, "you are not in the game")
	}
	if !r.board.Walkable(c) {
		return gamehost.Fail(pb.ErrBadMessage, "that cell cannot be used")
	}
	if r.occupied(c, p) {
		return gamehost.Fail(pb.ErrBadMessage, "that cell is taken")
	}
	p.pos, p.placed = c, true
	p.send(pb.MsgSanctumPlacedRes, c.pb())
	if r.allPlaced() {
		r.beginPlay(r.now()) // everybody chose
	}
	return nil
}

// occupied: another character that is in the game stands on c.
func (r *room) occupied(c Cell, except *player) bool {
	for _, q := range r.players {
		if q != except && q.alive && q.placed && q.pos == c {
			return true
		}
	}
	return false
}

// autoPlace puts the characters that did not choose on random free cells.
func (r *room) autoPlace() {
	free := r.board.FreeCells()
	r.rng.Shuffle(len(free), func(i, j int) { free[i], free[j] = free[j], free[i] })
	for _, p := range r.players {
		if !p.alive || p.placed {
			continue
		}
		for _, c := range free {
			if !r.occupied(c, p) {
				p.pos, p.placed = c, true
				p.send(pb.MsgSanctumPlacedRes, c.pb())
				break
			}
		}
	}
}

func (r *room) beginPlay(now time.Time) {
	for _, p := range r.players {
		p.start = p.pos
	}
	r.phase = phPlaying
	r.startedAt = now
	r.gameDeadline = now.Add(r.cfg.GameTime)
	r.sendRoomNoti()
	r.nextTurn()
}

// ---- Turns ----

// nextTurn gives the turn to the next character that is alive, in the order of
// the characters; it ends the game when only one is left.
func (r *room) nextTurn() {
	if r.alive() <= 1 {
		r.finish(r.endReason())
		return
	}
	n := len(r.players)
	for i := 1; i <= n; i++ {
		idx := (r.cur + i) % n
		if r.players[idx].alive {
			r.cur = idx
			break
		}
	}
	p := r.players[r.cur]
	r.turn++
	for _, sk := range Skills {
		if p.cd[sk] > 0 {
			p.cd[sk]--
		}
	}
	// RemainingMs 0 in the notice means the turn has no time limit.
	var turnMs int64
	if r.cfg.TurnTime > 0 {
		r.turnDeadline = r.now().Add(r.cfg.TurnTime)
		turnMs = r.cfg.TurnTime.Milliseconds()
	} else {
		r.turnDeadline = time.Time{}
	}
	if p.bot != nil {
		r.botAt = r.now().Add(r.botThink())
	}
	noti := &pb.SanctumTurnNoti{Turn: int32(r.turn), PlayerId: p.id, RemainingMs: turnMs}
	for _, sk := range Skills {
		noti.Skills = append(noti.Skills, &pb.SanctumSkillState{Skill: sk, Cooldown: int32(p.cd[sk])})
	}
	r.env.Broadcast(pb.MsgSanctumTurnNoti, noti)
}

func (r *room) skipTurn(now time.Time) {
	p := r.players[r.cur]
	r.record(ActionRecord{Turn: r.turn, PlayerID: p.id, CharacterID: p.ch.ID, From: p.pos, To: p.pos, Target: Cell{-1, -1}, Skipped: true, At: now})
	r.env.Broadcast(pb.MsgSanctumActNoti, &pb.SanctumActNoti{
		Turn: int32(r.turn), PlayerId: p.id, Skipped: true, LitSanctums: r.litCells(),
	})
	r.nextTurn()
}

func (r *room) record(a ActionRecord) {
	a.Seq = len(r.actions) + 1
	r.actions = append(r.actions, a)
}

func (r *room) litCells() []*pb.Cell {
	out := make([]*pb.Cell, 0, len(r.litOrder))
	for _, c := range r.litOrder {
		out = append(out, c.pb())
	}
	return out
}

func (r *room) onAct(p *player, req *pb.SanctumActReq) error {
	if r.phase != phPlaying {
		return gamehost.Fail(pb.ErrBadMessage, "the game is not being played")
	}
	if r.players[r.cur] != p {
		return gamehost.Fail(pb.ErrBadMessage, "it is not your turn")
	}
	def, ok := Def(req.Skill)
	if !ok {
		return gamehost.Fail(pb.ErrBadMessage, "choose a skill: you must use one after moving")
	}
	if p.cd[req.Skill] > 0 {
		return gamehost.Fail(pb.ErrBadMessage, "that skill is not ready yet")
	}
	to := cellOf(req.Move)
	if !r.board.CanMove(p.pos, to) || r.occupied(to, p) {
		return gamehost.Fail(pb.ErrBadMessage, "you cannot move there")
	}
	target := Cell{-1, -1}
	if req.Skill == Smite {
		target = cellOf(req.Target)
		if !r.board.In(target) {
			return gamehost.Fail(pb.ErrBadMessage, "choose a cell on the board for Smite")
		}
	}

	from := p.pos
	p.pos = to
	area := r.board.Area(req.Skill, to, target)
	p.cd[req.Skill] = def.Cooldown

	var hits []*pb.SanctumHit
	var hitRecs []HitRecord
	var newlyLit []Cell
	for _, c := range area {
		if r.board.IsSanctum(c) && !r.lit[c] {
			r.lit[c] = true
			r.litOrder = append(r.litOrder, c)
			newlyLit = append(newlyLit, c)
		}
		for _, q := range r.players {
			if q == p || !q.alive || q.pos != c {
				continue
			}
			dmg, mult, crit := Roll(r.rng, def.Damage, p.ch.Luck)
			q.health -= dmg
			dead := q.health <= 0
			if dead {
				q.health, q.alive = 0, false
			}
			hits = append(hits, &pb.SanctumHit{PlayerId: q.id, Damage: int32(dmg), Critical: crit, Multiplier: float32(mult), Health: int32(q.health), Dead: dead})
			hitRecs = append(hitRecs, HitRecord{PlayerID: q.id, Damage: dmg, Critical: crit, Mult: mult, Health: q.health, Dead: dead})
		}
	}
	r.record(ActionRecord{Turn: r.turn, PlayerID: p.id, CharacterID: p.ch.ID, From: from, To: to, Skill: req.Skill, Target: target, Hits: hitRecs, Lit: newlyLit, At: r.now()})

	noti := &pb.SanctumActNoti{Turn: int32(r.turn), PlayerId: p.id, Skill: req.Skill, Hits: hits, LitSanctums: r.litCells()}
	r.env.BroadcastExcept(p.sess, pb.MsgSanctumActNoti, noti)
	noti.Position = to.pb() // where the character ended is its own secret
	p.send(pb.MsgSanctumActNoti, noti)

	r.nextTurn()
	return nil
}

// ---- End ----

// finish ends the game: the result goes to everybody, the game is stored
// with the rewards, and the room sends everybody to the lobby.
func (r *room) finish(reason pb.SanctumEndReason) {
	if r.phase == phEnded {
		return
	}
	played := r.phase == phPlaying
	r.phase = phEnded
	ended := r.now()

	end := &pb.SanctumEndNoti{Reason: reason}
	rewarded := played && (reason == pb.SanctumEndReason_SANCTUM_END_LAST_STANDING || reason == pb.SanctumEndReason_SANCTUM_END_TIME_UP)
	best := -1
	for _, p := range r.players {
		if p.alive && p.health > best {
			best = p.health
		}
	}
	rec := GameRecord{RoomID: r.env.ID(), MapID: r.mapID, Reason: int(reason), StartedAt: r.startedAt, EndedAt: ended, Actions: r.actions}
	if played {
		for i, p := range r.players {
			var reward int64
			if rewarded && p.alive && p.bot == nil {
				reward = r.cfg.Reward
			}
			winner := rewarded && p.alive && p.health == best
			end.Results = append(end.Results, &pb.SanctumResult{
				PlayerId: p.id, Nickname: p.ch.Nickname, Health: int32(p.health), Alive: p.alive,
				Winner: winner, Reward: reward, Money: p.ch.Money + reward,
			})
			if p.bot != nil {
				continue // a bot has no character in the store
			}
			rec.Members = append(rec.Members, MemberRecord{
				PlayerID: p.id, CharacterID: p.ch.ID, Nickname: p.ch.Nickname, Luck: p.ch.Luck,
				StartHealth: p.max, FinalHealth: p.health, Alive: p.alive, Winner: winner, Reward: reward, TurnOrder: i + 1,
			})
		}
	}
	r.env.Broadcast(pb.MsgSanctumEndNoti, end)

	if played {
		store := r.cfg.Store
		log := r.env.Log()
		r.cfg.Run(func(ctx context.Context) {
			if id, err := store.SaveGame(ctx, rec); err != nil {
				log.Error("cannot store the game", "err", err)
			} else {
				log.Debug("game stored", "game", id)
			}
		})
	}
	if played {
		r.env.End()
	} else {
		r.env.EndUnserved() // it never began (too few characters): nobody pays for it
	}
}

// ---- Notifications ----

func (r *room) pbPhase() pb.SanctumPhase {
	switch r.phase {
	case phWaiting, phStarting:
		return pb.SanctumPhase_SANCTUM_WAITING
	case phPlacing:
		return pb.SanctumPhase_SANCTUM_PLACING
	case phPlaying:
		return pb.SanctumPhase_SANCTUM_PLAYING
	}
	return pb.SanctumPhase_SANCTUM_ENDED
}

func (r *room) remainingMs() int64 {
	var until time.Time
	switch r.phase {
	case phWaiting, phPlacing:
		until = r.deadline
	case phPlaying:
		until = r.gameDeadline
	default:
		return 0
	}
	if d := time.Until(until).Milliseconds(); d > 0 {
		return d
	}
	return 0
}

// sendRoomNoti tells everybody the phase and the characters. Luck is told to
// its owner only.
func (r *room) sendRoomNoti() {
	for _, to := range r.players {
		if to.left || to.bot != nil {
			continue
		}
		n := &pb.SanctumRoomNoti{
			Phase: r.pbPhase(), RemainingMs: r.remainingMs(), Owner: r.ownerID(),
			MinPlayers: MinPlayers, MaxPlayers: int32(r.env.MaxPlayers()),
		}
		for _, p := range r.players {
			if !p.loaded {
				continue
			}
			c := &pb.SanctumCharacter{PlayerId: p.id, Nickname: p.ch.Nickname, Health: int32(p.health), MaxHealth: int32(p.max), Alive: p.alive,
				Shape: int32(p.ch.Shape), Face: int32(p.ch.Face), Color: int32(p.ch.Color)}
			if p == to {
				c.Luck = int32(p.ch.Luck)
			}
			n.Characters = append(n.Characters, c)
		}
		to.sess.Send(pb.MsgSanctumRoomNoti, n)
	}
}
