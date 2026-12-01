//go:build integration && mysql

package e2e

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"

	"github.com/lemigeo/go-socket/internal/store"
)

// With the mysql tag the room table is the real one: GOSOCKET_TEST_DSN, e.g.
// user:pass@tcp(127.0.0.1:4406)/go_socket, with db/schema.sql applied.

type roomDB struct {
	*store.MySQL
	db *sql.DB
}

func openRoomDB(t *testing.T) roomDB {
	t.Helper()
	dsn := os.Getenv("GOSOCKET_TEST_DSN")
	if dsn == "" {
		t.Skip("GOSOCKET_TEST_DSN not set")
	}
	m, err := store.OpenMySQL(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(); m.Close() })
	return roomDB{m, db}
}

// row returns a room's status and participant count straight from the table.
func (d roomDB) row(t *testing.T, id uint64) (status uint8, participants uint32) {
	t.Helper()
	err := d.db.QueryRow("SELECT status, participants FROM room WHERE id = ?", id).Scan(&status, &participants)
	if err != nil {
		t.Fatalf("reading room %d: %v", id, err)
	}
	return status, participants
}
