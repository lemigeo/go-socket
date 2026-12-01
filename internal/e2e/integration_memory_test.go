//go:build integration && !mysql

package e2e

import (
	"testing"

	"github.com/lemigeo/go-socket/internal/store"
)

// Without the mysql tag the integration tests use the real Redis and keep the
// room table in memory.

type roomDB struct{ *store.Memory }

func openRoomDB(t *testing.T) roomDB {
	t.Log("room table: in memory (add -tags mysql for a real MySQL)")
	return roomDB{store.NewMemory()}
}

// row returns a room's status and participant count.
func (d roomDB) row(t *testing.T, id uint64) (status uint8, participants uint32) {
	t.Helper()
	r, ok := d.Snapshot()[id]
	if !ok {
		t.Fatalf("room %d is not in the table", id)
	}
	return r.Status, r.Participants
}
