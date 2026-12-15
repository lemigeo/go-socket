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
	"strconv"
	"testing"
	"time"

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

func TestMySQLFinish(t *testing.T) {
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
	finishScenario(t, ctx, s, 424244)
}

// An IAM account keeps its number, and a second Resolve of the same account
// from another connection does not make a second row.
func TestMySQLUsers(t *testing.T) {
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

	iamID := "00000000-0000-4000-8000-" + strconv.FormatInt(time.Now().UnixNano()%1000000000000, 10)
	for len(iamID) < 36 {
		iamID += "0"
	}
	iamID = iamID[:36]
	a, err := s.Resolve(ctx, iamID)
	if err != nil || a == 0 {
		t.Fatalf("resolve: %d %v", a, err)
	}
	if b, err := s.Resolve(ctx, iamID); err != nil || b != a {
		t.Fatalf("resolve again: %d %v, want %d", b, err, a)
	}
	if id, ok, err := s.Lookup(ctx, a); err != nil || !ok || id != iamID {
		t.Fatalf("lookup: %q %v %v", id, ok, err)
	}
}
