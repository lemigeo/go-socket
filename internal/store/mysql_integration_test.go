//go:build mysql

package store

// Runs against a real MySQL. Needs the driver in go.mod and a database with
// db/schema.sql applied:
//
//	go get github.com/go-sql-driver/mysql
//	GOSOCKET_TEST_DSN='user:pass@tcp(127.0.0.1:4406)/go_socket' go test -tags mysql ./internal/store
//
// It only creates its own rooms (and deactivates them again); other rows are
// left alone, but rooms it creates stay in the table as inactive rows.

import (
	"context"
	"errors"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

func TestMySQLRoundTrip(t *testing.T) {
	dsn := os.Getenv("GOSOCKET_TEST_DSN")
	if dsn == "" {
		t.Skip("GOSOCKET_TEST_DSN not set")
	}
	ctx := context.Background()
	s, err := OpenMySQL(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	id, err := s.Create(ctx, "한글 방 이름", 12345)
	if err != nil || id == 0 {
		t.Fatalf("create: id=%d err=%v", id, err)
	}
	defer s.Leave(ctx, id)

	r, err := s.Join(ctx, id, 2)
	if err != nil || r.Name != "한글 방 이름" || r.Participants != 2 {
		t.Fatalf("join: %+v %v", r, err)
	}
	if _, err := s.Join(ctx, id, 2); !errors.Is(err, ErrRoomFull) {
		t.Fatalf("want ErrRoomFull, got %v", err)
	}
	if _, err := s.Join(ctx, id+1_000_000_000, 2); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("want ErrRoomNotFound, got %v", err)
	}

	list, err := s.ListActive(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range list {
		found = found || (x.ID == id && x.Participants == 2)
	}
	if !found {
		t.Fatalf("room %d missing from the active list", id)
	}

	if err := s.Leave(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.Leave(ctx, id); err != nil { // last one out
		t.Fatal(err)
	}
	var status uint8
	var participants uint32
	row := s.db.QueryRowContext(ctx, "SELECT status, participants FROM room WHERE id = ?", id)
	if err := row.Scan(&status, &participants); err != nil {
		t.Fatal(err)
	}
	if status != StatusInactive || participants != 0 {
		t.Fatalf("after the last leave: status=%d participants=%d", status, participants)
	}
	if _, err := s.Join(ctx, id, 2); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("an inactive room must not be joinable, got %v", err)
	}
}

func TestMySQLStart(t *testing.T) {
	dsn := os.Getenv("GOSOCKET_TEST_DSN")
	if dsn == "" {
		t.Skip("GOSOCKET_TEST_DSN not set")
	}
	ctx := context.Background()
	s, err := OpenMySQL(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	startScenario(t, ctx, s, 424242)
}

func TestMySQLLeaveWaitingAndDisband(t *testing.T) {
	dsn := os.Getenv("GOSOCKET_TEST_DSN")
	if dsn == "" {
		t.Skip("GOSOCKET_TEST_DSN not set")
	}
	ctx := context.Background()
	s, err := OpenMySQL(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	leaveScenario(t, ctx, s, 424243)
}
