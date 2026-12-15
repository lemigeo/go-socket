package sanctum

import (
	"math"
	"math/rand"

	"github.com/lemigeo/go-socket/internal/pb"
)

// Skill is a skill a character can use; the values are the wire values.
type Skill = pb.SanctumSkill

const (
	Strike   = pb.SanctumSkill_SANCTUM_STRIKE
	Diagonal = pb.SanctumSkill_SANCTUM_DIAGONAL
	Smite    = pb.SanctumSkill_SANCTUM_SMITE
)

// Skills is the order the three skills are listed to the clients.
var Skills = []Skill{Strike, Diagonal, Smite}

// SkillDef is what a skill does.
type SkillDef struct {
	Damage   int // before a critical hit
	Cooldown int // turns of the character that must pass before it can be used again
}

// Every character enters with these three skills.
var skillDefs = map[Skill]SkillDef{
	Strike:   {Damage: 10, Cooldown: 2},
	Diagonal: {Damage: 15, Cooldown: 4},
	Smite:    {Damage: 30, Cooldown: 5},
}

// Def returns the definition of s; ok is false for something that is not a skill.
func Def(s Skill) (SkillDef, bool) {
	d, ok := skillDefs[s]
	return d, ok
}

var eight = []Cell{{-1, -1}, {0, -1}, {1, -1}, {-1, 0}, {1, 0}, {-1, 1}, {0, 1}, {1, 1}}
var diagonals = []Cell{{-1, -1}, {1, -1}, {-1, 1}, {1, 1}}

// Area is the cells a skill used from from (with target for Smite) covers.
// The own cell is never part of it. Mountains and fences do not stop a skill.
func (b *Board) Area(s Skill, from, target Cell) []Cell {
	var out []Cell
	switch s {
	case Strike:
		for _, d := range eight {
			if c := (Cell{from.X + d.X, from.Y + d.Y}); b.In(c) {
				out = append(out, c)
			}
		}
	case Diagonal:
		for _, d := range diagonals {
			for c := (Cell{from.X + d.X, from.Y + d.Y}); b.In(c); c = (Cell{c.X + d.X, c.Y + d.Y}) {
				out = append(out, c)
			}
		}
	case Smite:
		if b.In(target) && target != from {
			out = append(out, target)
		}
	}
	return out
}

// Roll decides one hit. luck is the chance of a critical hit in 1/1000; a
// critical hit does 1.5 or 2 times the damage, either one as likely as the
// other. It returns the damage and the multiplier used (1 for a normal hit).
func Roll(rng *rand.Rand, base, luck int) (damage int, multiplier float64, critical bool) {
	multiplier = 1
	if rng.Intn(1000) < luck {
		critical = true
		multiplier = 1.5
		if rng.Intn(2) == 0 {
			multiplier = 2
		}
	}
	return int(math.Round(float64(base) * multiplier)), multiplier, critical
}
