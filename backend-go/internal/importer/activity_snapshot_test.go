package importer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"player-stats-backend-go/internal/storage"
)

func TestActivitySnapshotUsesExactAccountsAndDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.csv")
	data := "2026-12-05,09:00:00,Steve,破坏方块\n" +
		"2026-12-05,10:00:00,STEVE,放置方块\n" +
		"2026-12-05,11:00:00,Steve2,放置方块\n" +
		"2026-12-04,11:00:00,Steve,放置方块\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	indexed := &activitySnapshot{players: make(map[string]SnapshotActivity)}
	if err := indexed.scan(context.Background(), newParser(time.UTC), path, "2026-12-05"); err != nil {
		t.Fatal(err)
	}
	player := indexed.players[storage.Fold("Steve")]
	if player.Broken != 1 || player.Placed != 1 || indexed.latest.Hour() != 11 {
		t.Fatalf("unexpected totals %+v latest %v", player, indexed.latest)
	}
}
