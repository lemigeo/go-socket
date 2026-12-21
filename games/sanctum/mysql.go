package sanctum

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// MySQL stores sanctum's data in the sanctum_* tables (db/sanctum.sql). It
// keeps no state of its own. The program that opens the *sql.DB imports the
// MySQL driver.
type MySQL struct {
	db *sql.DB
}

// NewMySQL wraps an open database.
func NewMySQL(db *sql.DB) *MySQL { return &MySQL{db: db} }

// OpenMySQL connects with a go-sql-driver/mysql DSN. The caller imports the driver.
func OpenMySQL(ctx context.Context, dsn string) (*MySQL, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, fmt.Errorf("sanctum: cannot reach MySQL: %w", err)
	}
	return &MySQL{db: db}, nil
}

// Close closes the database.
func (s *MySQL) Close() error { return s.db.Close() }

func (s *MySQL) LoadOrCreateCharacter(ctx context.Context, playerID string, def Character) (Character, error) {
	uid, ok := parseID(playerID)
	if !ok {
		return Character{}, ErrBadPlayerID
	}
	// The unique key on uid makes two servers creating the same character at
	// once safe: one insert wins and both read the winner's row.
	if _, err := s.db.ExecContext(ctx,
		"INSERT INTO sanctum_character (uid, nickname, health, luck, shape, face, color, money, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 0, NOW(), NOW()) "+
			"ON DUPLICATE KEY UPDATE id = id",
		uid, def.Nickname, def.Health, def.Luck, def.Shape, def.Face, def.Color); err != nil {
		return Character{}, err
	}
	c := Character{PlayerID: playerID}
	err := s.db.QueryRowContext(ctx,
		"SELECT id, nickname, health, luck, money, shape, face, color FROM sanctum_character WHERE uid = ?", uid).
		Scan(&c.ID, &c.Nickname, &c.Health, &c.Luck, &c.Money, &c.Shape, &c.Face, &c.Color)
	if err != nil {
		return Character{}, err
	}
	return c, nil
}

func (s *MySQL) SaveLook(ctx context.Context, playerID string, shape, face, color int) error {
	uid, ok := parseID(playerID)
	if !ok {
		return ErrBadPlayerID
	}
	_, err := s.db.ExecContext(ctx,
		"UPDATE sanctum_character SET shape = ?, face = ?, color = ?, updated_at = NOW() WHERE uid = ?",
		shape, face, color, uid)
	return err
}

func (s *MySQL) FindOrSaveMap(ctx context.Context, hash string, data MapData) (uint64, bool, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, false, err
	}
	// INSERT IGNORE on the unique hash: the row is stored once, and
	// RowsAffected says whether this call stored it.
	res, err := s.db.ExecContext(ctx,
		"INSERT IGNORE INTO sanctum_map (hash, size, data, created_at) VALUES (?, ?, ?, NOW())",
		hash, data.Size, string(raw))
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	var id uint64
	if err := s.db.QueryRowContext(ctx, "SELECT id FROM sanctum_map WHERE hash = ?", hash).Scan(&id); err != nil {
		return 0, false, err
	}
	return id, n > 0, nil
}

func (s *MySQL) SaveGame(ctx context.Context, rec GameRecord) (uint64, error) {
	roomID, _ := parseID(rec.RoomID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() // a no-op after Commit

	var mapID any // NULL when the map could not be stored
	if rec.MapID != 0 {
		mapID = rec.MapID
	}
	res, err := tx.ExecContext(ctx,
		"INSERT INTO sanctum_game (room_id, map_id, players, end_reason, started_at, ended_at) VALUES (?, ?, ?, ?, ?, ?)",
		roomID, mapID, len(rec.Members), rec.Reason, rec.StartedAt, rec.EndedAt)
	if err != nil {
		return 0, err
	}
	gid, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}

	for _, m := range rec.Members {
		uid, ok := parseID(m.PlayerID)
		if !ok {
			return 0, ErrBadPlayerID
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO sanctum_game_member (game_id, uid, character_id, nickname, luck, start_health, final_health, alive, winner, reward, turn_order) "+
				"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			gid, uid, m.CharacterID, m.Nickname, m.Luck, m.StartHealth, m.FinalHealth, m.Alive, m.Winner, m.Reward, m.TurnOrder); err != nil {
			return 0, err
		}
		if m.Reward != 0 {
			if _, err := tx.ExecContext(ctx,
				"UPDATE sanctum_character SET money = money + ?, updated_at = NOW() WHERE id = ?", m.Reward, m.CharacterID); err != nil {
				return 0, err
			}
		}
	}

	for _, a := range rec.Actions {
		uid, _ := parseID(a.PlayerID)
		hits, err := json.Marshal(a.Hits)
		if err != nil {
			return 0, err
		}
		lit, err := json.Marshal(a.Lit)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO sanctum_action_log (game_id, seq, turn, uid, character_id, from_x, from_y, to_x, to_y, skill, target_x, target_y, skipped, hits, lit, acted_at) "+
				"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			gid, a.Seq, a.Turn, uid, a.CharacterID, a.From.X, a.From.Y, a.To.X, a.To.Y, int(a.Skill), a.Target.X, a.Target.Y,
			a.Skipped, string(hits), string(lit), a.At); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return uint64(gid), nil
}
