package activity

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"player-stats-backend-go/internal/config"
	"player-stats-backend-go/internal/importer"
	"player-stats-backend-go/internal/settings"
	"player-stats-backend-go/internal/stats"
	"player-stats-backend-go/internal/storage"
)

func TestHistoryReadsPastThirtyOneDaysAndKeepsTodaySeparate(t *testing.T) {
	ctx := context.Background()
	location := time.UTC
	cfg := config.Config{
		DatabasePath:             filepath.Join(t.TempDir(), "player.db"),
		Location:                 location,
		LiveLogSnapshotDirectory: t.TempDir(),
	}
	db, err := storage.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := storage.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := storage.EnsureDefaults(ctx, db, cfg); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	first, last, today := storage.Date(now.AddDate(0, 0, -70)), storage.Date(now.AddDate(0, 0, -68)), storage.Date(now)
	if _, err := db.ExecContext(ctx, "insert into players values (1,'steve','Steve'),(2,'steve2','Steve2')"); err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{first, last, today} {
		_, err := db.ExecContext(ctx, "insert into import_files(source_id,relative_path,log_date,file_size,last_modified,content_hash,parser_version,imported_at,row_count,ignored_count) values ('main',?,?,1,1,'hash',1,1,1,0)", day+".csv", day)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "insert into player_daily_stats values ('main',1,?,14,7),('main',1,?,2,1),('main',2,?,99,99)", first, today, first); err != nil {
		t.Fatal(err)
	}
	live := importer.NewService(db, cfg, settings.NewService(db, cfg))
	defer live.CloseLiveLogSnapshots()
	service := New(stats.NewService(db, cfg), live, location)
	result, err := service.Query(ctx, "Steve", Input{Scope: "all", ServerID: "main"}, false)
	if err != nil {
		t.Fatal(err)
	}
	row := result.Servers[0]
	if result.Scope != "all" || result.FromDate != first || result.ToDate != today ||
		row.Counts == nil || row.Counts.Broken != 16 || row.Counts.Placed != 8 ||
		row.ArchiveToDate != last || row.ArchivedDays != 2 || row.ArchiveMissingDays != 1 || len(row.Days) != 0 {
		t.Fatalf("wrong history result: %+v / %+v", result, row)
	}
	if _, err := service.Query(ctx, "Steve", Input{Scope: "all"}, true); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("wrong full trend error: %v", err)
	}
}
