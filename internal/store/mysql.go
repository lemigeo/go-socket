package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// MySQL stores rooms in the `room` table (see db/schema.sql). It keeps no
// state of its own, so any number of lobby servers can use the same database.
type MySQL struct {
	db *sql.DB
}

// OpenMySQL connects using a go-sql-driver/mysql DSN such as
//
//	user:password@tcp(127.0.0.1:4406)/go_socket?charset=utf8mb4
//
// The caller must import the driver (blank import) so that "mysql" is
// registered; otherwise sql.Open reports an unknown driver.
func OpenMySQL(ctx context.Context, dsn string) (*MySQL, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4) // the Worker runs one statement at a time; a few spare connections are plenty
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: cannot reach MySQL: %w", err)
	}
	return &MySQL{db: db}, nil
}

func (s *MySQL) Create(ctx context.Context, name string, uid uint64) (uint64, error) {
	return s.CreateWithMax(ctx, name, uid, 0)
}

// CreateWithMax stores the room's own capacity in max_players (0: none).
func (s *MySQL) CreateWithMax(ctx context.Context, name string, uid uint64, max uint32) (uint64, error) {
	res, err := s.db.ExecContext(ctx,
		"INSERT INTO room (name, uid, participants, max_players, status, created_at, updated_at) VALUES (?, ?, 1, ?, ?, NOW(), NOW())",
		name, uid, max, StatusActive)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return uint64(id), nil
}

// Join takes the seat with one conditional UPDATE, so two lobby servers can
// never both take the last seat.
func (s *MySQL) Join(ctx context.Context, id uint64, max uint32) (Room, error) {
	res, err := s.db.ExecContext(ctx,
		"UPDATE room SET participants = participants + 1, updated_at = NOW() WHERE id = ? AND status = ? AND participants < IF(max_players > 0 AND max_players < ?, max_players, ?)",
		id, StatusActive, max, max)
	if err != nil {
		return Room{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Room{}, err
	}
	var (
		name         string
		participants uint32
		status       uint8
		maxPlayers   uint32
		ageSec       int64
	)
	err = s.db.QueryRowContext(ctx, "SELECT name, participants, status, max_players, TIMESTAMPDIFF(SECOND, created_at, NOW()) FROM room WHERE id = ?", id).
		Scan(&name, &participants, &status, &maxPlayers, &ageSec)
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, ErrRoomNotFound
	}
	if err != nil {
		return Room{}, err
	}
	switch {
	case n == 1:
		return Room{ID: id, Name: name, Participants: participants, Max: maxPlayers, Age: age(ageSec)}, nil
	case status == StatusPlaying:
		return Room{}, ErrRoomStarted
	case status != StatusActive:
		return Room{}, ErrRoomNotFound
	default:
		return Room{}, ErrRoomFull // active, but participants >= max
	}
}

// age turns the seconds TIMESTAMPDIFF gives into a duration (never negative).
func age(sec int64) time.Duration {
	if sec < 0 {
		sec = 0
	}
	return time.Duration(sec) * time.Second
}

func (s *MySQL) Start(ctx context.Context, id, uid uint64) (Room, error) {
	return s.start(ctx, id, uid, false, 0)
}

func (s *MySQL) StartNow(ctx context.Context, id, uid uint64) (Room, error) {
	return s.start(ctx, id, uid, true, 0)
}

func (s *MySQL) StartExpired(ctx context.Context, id, uid uint64, wait time.Duration) (Room, error) {
	return s.start(ctx, id, uid, false, wait)
}

// start flips active -> playing with one conditional UPDATE that also checks
// the creator, so the game starts at most once, whichever lobby server gets
// the request. A room with its own capacity must be full unless force is set
// or the room is at least expiry old (expiry > 0, whole seconds, rounded up).
// When it changes nothing, a SELECT says why.
func (s *MySQL) start(ctx context.Context, id, uid uint64, force bool, expiry time.Duration) (Room, error) {
	query := "UPDATE room SET status = ?, updated_at = NOW() WHERE id = ? AND uid = ? AND status = ?"
	args := []any{StatusPlaying, id, uid, StatusActive}
	if !force {
		if expiry > 0 {
			query += " AND (max_players = 0 OR participants >= max_players OR TIMESTAMPDIFF(SECOND, created_at, NOW()) >= ?)"
			args = append(args, int64((expiry+time.Second-1)/time.Second))
		} else {
			query += " AND (max_players = 0 OR participants >= max_players)"
		}
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return Room{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Room{}, err
	}
	var (
		name         string
		participants uint32
		owner        uint64
		status       uint8
		maxPlayers   uint32
	)
	err = s.db.QueryRowContext(ctx, "SELECT name, participants, uid, status, max_players FROM room WHERE id = ?", id).
		Scan(&name, &participants, &owner, &status, &maxPlayers)
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, ErrRoomNotFound
	}
	if err != nil {
		return Room{}, err
	}
	switch {
	case n == 1:
		return Room{ID: id, Name: name, Participants: participants, Max: maxPlayers}, nil
	case status == StatusInactive:
		return Room{}, ErrRoomNotFound
	case owner != uid:
		return Room{}, ErrNotOwner
	case status == StatusActive:
		return Room{}, ErrRoomNotFull // active and the creator's, so only the seats kept the UPDATE from matching
	default:
		return Room{}, ErrRoomStarted
	}
}

func (s *MySQL) Reopen(ctx context.Context, id uint64) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE room SET status = ?, updated_at = NOW() WHERE id = ? AND status = ?",
		StatusActive, id, StatusPlaying)
	return err
}

// Leave decrements the count and deactivates the room in the same statement.
// MySQL evaluates the assignments left to right, so status is decided from the
// count before it is decremented.
func (s *MySQL) Leave(ctx context.Context, id uint64) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE room SET status = IF(participants <= 1, ?, status), participants = IF(participants > 0, participants - 1, 0), updated_at = NOW() WHERE id = ?",
		StatusInactive, id)
	return err
}

// LeaveWaiting is Leave restricted to waiting rooms (status = active). When
// the UPDATE changes nothing, a SELECT says why.
func (s *MySQL) LeaveWaiting(ctx context.Context, id uint64) (Room, error) {
	res, err := s.db.ExecContext(ctx,
		"UPDATE room SET status = IF(participants <= 1, ?, status), participants = IF(participants > 0, participants - 1, 0), updated_at = NOW() WHERE id = ? AND status = ?",
		StatusInactive, id, StatusActive)
	if err != nil {
		return Room{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Room{}, err
	}
	var (
		name         string
		participants uint32
		status       uint8
		maxPlayers   uint32
		ageSec       int64
	)
	err = s.db.QueryRowContext(ctx, "SELECT name, participants, status, max_players, TIMESTAMPDIFF(SECOND, created_at, NOW()) FROM room WHERE id = ?", id).
		Scan(&name, &participants, &status, &maxPlayers, &ageSec)
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, ErrRoomNotFound
	}
	if err != nil {
		return Room{}, err
	}
	switch {
	case n == 1:
		return Room{ID: id, Name: name, Participants: participants, Max: maxPlayers, Age: age(ageSec)}, nil
	case status == StatusPlaying:
		return Room{}, ErrRoomStarted
	default:
		return Room{}, ErrRoomNotFound
	}
}

// Disband deactivates a waiting room in one conditional UPDATE.
func (s *MySQL) Disband(ctx context.Context, id uint64) error {
	res, err := s.db.ExecContext(ctx,
		"UPDATE room SET status = ?, participants = 0, updated_at = NOW() WHERE id = ? AND status = ?",
		StatusInactive, id, StatusActive)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	var status uint8
	err = s.db.QueryRowContext(ctx, "SELECT status FROM room WHERE id = ?", id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRoomNotFound
	}
	if err != nil {
		return err
	}
	if status == StatusPlaying {
		return ErrRoomStarted
	}
	return ErrRoomNotFound
}

// Finish closes the room in one UPDATE; a room that is closed already matches nothing.
func (s *MySQL) Finish(ctx context.Context, id uint64) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE room SET status = ?, participants = 0, updated_at = NOW() WHERE id = ? AND status <> ?",
		StatusInactive, id, StatusInactive)
	return err
}

func (s *MySQL) ListActive(ctx context.Context, limit int) ([]Room, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, name, participants, max_players FROM room WHERE status = ? ORDER BY id LIMIT ?", StatusActive, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Room
	for rows.Next() {
		var r Room
		if err := rows.Scan(&r.ID, &r.Name, &r.Participants, &r.Max); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *MySQL) Close() error { return s.db.Close() }
