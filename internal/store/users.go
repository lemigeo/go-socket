package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
)

// Users maps IAM accounts to the numeric player ID this game uses (the room
// table and the characters store it as a number). IAM identifies an account
// by a UUID that never changes; the first time an account logs in it gets the
// next free number, and keeps it. Several gateways can share one Users.
type Users interface {
	// Resolve returns the player ID of an IAM account, creating it on the first call.
	Resolve(ctx context.Context, iamID string) (uid uint64, err error)
	// Lookup returns the IAM account of a player ID; ok is false for an unknown one.
	Lookup(ctx context.Context, uid uint64) (iamID string, ok bool, err error)
}

// MemoryUsers is a Users that lives in process memory (tests, local runs).
type MemoryUsers struct {
	mu    sync.Mutex
	next  uint64
	byIAM map[string]uint64
	byUID map[uint64]string
}

func NewMemoryUsers() *MemoryUsers {
	return &MemoryUsers{byIAM: map[string]uint64{}, byUID: map[uint64]string{}}
}

func (m *MemoryUsers) Resolve(_ context.Context, iamID string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if uid, ok := m.byIAM[iamID]; ok {
		return uid, nil
	}
	m.next++
	m.byIAM[iamID], m.byUID[m.next] = m.next, iamID
	return m.next, nil
}

func (m *MemoryUsers) Lookup(_ context.Context, uid uint64) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byUID[uid]
	return id, ok, nil
}

// Resolve looks the account up in the iam_user table (see db/schema.sql) and
// inserts it when it is new. The unique key on iam_id makes two gateways that
// insert the same account at once end up with one row.
func (s *MySQL) Resolve(ctx context.Context, iamID string) (uint64, error) {
	var uid uint64
	err := s.db.QueryRowContext(ctx, "SELECT uid FROM iam_user WHERE iam_id = ?", iamID).Scan(&uid)
	if err == nil {
		return uid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, "INSERT IGNORE INTO iam_user (iam_id, created_at) VALUES (?, NOW())", iamID); err != nil {
		return 0, err
	}
	err = s.db.QueryRowContext(ctx, "SELECT uid FROM iam_user WHERE iam_id = ?", iamID).Scan(&uid)
	return uid, err
}

func (s *MySQL) Lookup(ctx context.Context, uid uint64) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx, "SELECT iam_id FROM iam_user WHERE uid = ?", uid).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	return id, true, nil
}

var (
	_ Users = (*MemoryUsers)(nil)
	_ Users = (*MySQL)(nil)
)
