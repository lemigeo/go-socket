package sanctum

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"sort"

	"github.com/lemigeo/go-socket/internal/pb"
)

// Players per room: the board only has room for this many characters.
const (
	MinPlayers = 2
	MaxPlayers = 6
	minSize    = 5
	maxSize    = 9
)

// SizeFor is the side of the board for this many players: the board grows
// with the players, from 5 x 5 for 2 to 9 x 9 for 6.
func SizeFor(players int) int {
	n := players + 3
	if n < minSize {
		n = minSize
	}
	if n > maxSize {
		n = maxSize
	}
	return n
}

// Cell is a cell of the board; X grows to the right, Y downwards, from 0.
type Cell struct {
	X int `json:"x"`
	Y int `json:"y"`
}

func (c Cell) pb() *pb.Cell { return &pb.Cell{X: int32(c.X), Y: int32(c.Y)} }

func cellOf(c *pb.Cell) Cell {
	if c == nil {
		return Cell{-1, -1}
	}
	return Cell{int(c.X), int(c.Y)}
}

// Fence is a wall on the east edge of (X, Y), or on its south edge when South is set.
type Fence struct {
	X     int  `json:"x"`
	Y     int  `json:"y"`
	South bool `json:"south,omitempty"`
}

// MapData is what makes a map: the same data is the same map. It is what is
// stored in the database, in canonical order (see Board.Data).
type MapData struct {
	Size      int     `json:"size"`
	Mountains []Cell  `json:"mountains"`
	Fences    []Fence `json:"fences"`
	Sanctums  []Cell  `json:"sanctums"`
}

// Board is the map of one game. It does not change while the game is played
// (what lights up is the room's state, not the board's).
type Board struct {
	Size     int
	mountain []bool // Size*Size, index y*Size+x
	east     []bool // a fence between (x,y) and (x+1,y)
	south    []bool // a fence between (x,y) and (x,y+1)
	sanctum  []bool
}

func newBoard(size int) *Board {
	n := size * size
	return &Board{Size: size, mountain: make([]bool, n), east: make([]bool, n), south: make([]bool, n), sanctum: make([]bool, n)}
}

func (b *Board) idx(c Cell) int { return c.Y*b.Size + c.X }

// In reports whether c is on the board.
func (b *Board) In(c Cell) bool { return c.X >= 0 && c.Y >= 0 && c.X < b.Size && c.Y < b.Size }

func (b *Board) IsMountain(c Cell) bool { return b.In(c) && b.mountain[b.idx(c)] }
func (b *Board) IsSanctum(c Cell) bool  { return b.In(c) && b.sanctum[b.idx(c)] }

// Walkable is a cell a character can stand on.
func (b *Board) Walkable(c Cell) bool { return b.In(c) && !b.mountain[b.idx(c)] }

// Blocked reports whether a fence is between the neighbouring cells a and b.
func (b *Board) fenceBetween(a, c Cell) bool {
	switch {
	case a.Y == c.Y && c.X == a.X+1:
		return b.east[b.idx(a)]
	case a.Y == c.Y && a.X == c.X+1:
		return b.east[b.idx(c)]
	case a.X == c.X && c.Y == a.Y+1:
		return b.south[b.idx(a)]
	case a.X == c.X && a.Y == c.Y+1:
		return b.south[b.idx(c)]
	}
	return false
}

// CanMove reports whether a character on from may end its move on to: it stays,
// or goes one cell up, down, left or right onto a walkable cell with no fence
// in between.
func (b *Board) CanMove(from, to Cell) bool {
	if !b.Walkable(from) || !b.Walkable(to) {
		return false
	}
	dx, dy := to.X-from.X, to.Y-from.Y
	if dx == 0 && dy == 0 {
		return true
	}
	if abs(dx)+abs(dy) != 1 {
		return false
	}
	return !b.fenceBetween(from, to)
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// Sanctums lists the sanctum cells, row by row.
func (b *Board) Sanctums() []Cell {
	var out []Cell
	for y := 0; y < b.Size; y++ {
		for x := 0; x < b.Size; x++ {
			if b.sanctum[y*b.Size+x] {
				out = append(out, Cell{x, y})
			}
		}
	}
	return out
}

// FreeCells lists the cells a character can start on.
func (b *Board) FreeCells() []Cell {
	var out []Cell
	for y := 0; y < b.Size; y++ {
		for x := 0; x < b.Size; x++ {
			if !b.mountain[y*b.Size+x] {
				out = append(out, Cell{x, y})
			}
		}
	}
	return out
}

// connected reports whether every walkable cell can be reached from every
// other one, so nobody starts in a pocket that the fences close off.
func (b *Board) connected() bool {
	free := b.FreeCells()
	if len(free) == 0 {
		return false
	}
	seen := make([]bool, b.Size*b.Size)
	queue := []Cell{free[0]}
	seen[b.idx(free[0])] = true
	count := 1
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		for _, d := range []Cell{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
			n := Cell{c.X + d.X, c.Y + d.Y}
			if !b.Walkable(n) || seen[b.idx(n)] || b.fenceBetween(c, n) {
				continue
			}
			seen[b.idx(n)] = true
			count++
			queue = append(queue, n)
		}
	}
	return count == len(free)
}

// GenerateBoard makes a random map for this many players. Every walkable cell
// can be reached from every other one, and there are at least two cells per
// player. If chance keeps producing closed-off maps, the last resort is an
// open field with no mountains and fences.
func GenerateBoard(rng *rand.Rand, players int) *Board {
	size := SizeFor(players)
	cells := size * size
	for attempt := 0; attempt < 100; attempt++ {
		b := newBoard(size)
		for _, i := range rng.Perm(cells)[:cells*12/100] {
			b.mountain[i] = true
		}
		for n := cells * 15 / 100; n > 0; n-- {
			c := Cell{rng.Intn(size), rng.Intn(size)}
			if rng.Intn(2) == 0 {
				if c.X < size-1 {
					b.east[b.idx(c)] = true
				}
			} else if c.Y < size-1 {
				b.south[b.idx(c)] = true
			}
		}
		if len(b.FreeCells()) < players*2 || !b.connected() {
			continue
		}
		b.placeSanctums(rng)
		return b
	}
	b := newBoard(size)
	b.placeSanctums(rng)
	return b
}

func (b *Board) placeSanctums(rng *rand.Rand) {
	n := b.Size * b.Size / 10
	if n < 3 {
		n = 3
	}
	free := b.FreeCells()
	for _, i := range rng.Perm(len(free))[:n] {
		b.sanctum[b.idx(free[i])] = true
	}
}

// Data is the board in canonical order: the same board always gives the same data.
func (b *Board) Data() MapData {
	d := MapData{Size: b.Size, Mountains: []Cell{}, Fences: []Fence{}, Sanctums: []Cell{}}
	for y := 0; y < b.Size; y++ {
		for x := 0; x < b.Size; x++ {
			i := y*b.Size + x
			if b.mountain[i] {
				d.Mountains = append(d.Mountains, Cell{x, y})
			}
			if b.east[i] {
				d.Fences = append(d.Fences, Fence{X: x, Y: y})
			}
			if b.south[i] {
				d.Fences = append(d.Fences, Fence{X: x, Y: y, South: true})
			}
			if b.sanctum[i] {
				d.Sanctums = append(d.Sanctums, Cell{x, y})
			}
		}
	}
	return d
}

// Hash identifies the map: the SHA-256 of its canonical JSON, in hex. Two
// games on the same map have the same hash, which is how the database knows
// a map it has seen.
func (b *Board) Hash() string {
	raw, _ := json.Marshal(b.Data()) // plain structs: cannot fail
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// BoardFromData rebuilds a board from stored data. It rejects data that does
// not describe a board of the sizes the game uses.
func BoardFromData(d MapData) (*Board, bool) {
	if d.Size < minSize || d.Size > maxSize {
		return nil, false
	}
	b := newBoard(d.Size)
	for _, c := range d.Mountains {
		if !b.In(c) {
			return nil, false
		}
		b.mountain[b.idx(c)] = true
	}
	for _, c := range d.Sanctums {
		if !b.In(c) {
			return nil, false
		}
		b.sanctum[b.idx(c)] = true
	}
	for _, f := range d.Fences {
		c := Cell{f.X, f.Y}
		if !b.In(c) {
			return nil, false
		}
		if f.South {
			b.south[b.idx(c)] = true
		} else {
			b.east[b.idx(c)] = true
		}
	}
	return b, true
}

// toPB is the map as the clients get it.
func (b *Board) toPB(mapID uint64) *pb.SanctumMapNoti {
	d := b.Data()
	m := &pb.SanctumMapNoti{Size: int32(d.Size), MapId: int64(mapID)}
	for _, c := range d.Mountains {
		m.Mountains = append(m.Mountains, &pb.Cell{X: int32(c.X), Y: int32(c.Y)})
	}
	for _, c := range d.Sanctums {
		m.Sanctums = append(m.Sanctums, &pb.Cell{X: int32(c.X), Y: int32(c.Y)})
	}
	for _, f := range d.Fences {
		m.Fences = append(m.Fences, &pb.SanctumFence{X: int32(f.X), Y: int32(f.Y), South: f.South})
	}
	return m
}

func sortCells(cs []Cell) {
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].Y != cs[j].Y {
			return cs[i].Y < cs[j].Y
		}
		return cs[i].X < cs[j].X
	})
}
