//go:build mysql

package sanctum

// Runs against a real MySQL with db/schema.sql and db/sanctum.sql applied:
//
//	GOSOCKET_TEST_DSN='user:pass@tcp(127.0.0.1:4406)/go_socket' go test -tags mysql ./games/sanctum
//
// It uses a character of its own (the user ID below) and leaves its rows behind.

import (
	"context"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

func TestMySQLStore(t *testing.T) {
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
	// The scenario expects a character that does not exist yet and money 0.
	if _, err := s.db.ExecContext(ctx, "DELETE FROM sanctum_character WHERE uid = ?", 424251); err != nil {
		t.Fatal(err)
	}
	storeScenario(t, ctx, s, "424251")

	var games, members, actions int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(DISTINCT g.id), COUNT(DISTINCT m.id), COUNT(DISTINCT a.id) FROM sanctum_game g "+
			"JOIN sanctum_game_member m ON m.game_id = g.id JOIN sanctum_action_log a ON a.game_id = g.id WHERE m.uid = ?", 424251).
		Scan(&games, &members, &actions); err != nil {
		t.Fatal(err)
	}
	if games < 2 || members < 2 || actions < 4 {
		t.Fatalf("rows: games %d members %d actions %d", games, members, actions)
	}
}
