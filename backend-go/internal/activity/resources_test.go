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

func TestResourcesAndMilestonesReadDatabaseFacts(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		DatabasePath:             filepath.Join(t.TempDir(), "player.db"),
		Location:                 time.UTC,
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

	if _, err := db.ExecContext(ctx, "insert into players values (1,'steve','Steve')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "insert into import_files(id,source_id,relative_path,log_date,file_size,last_modified,content_hash,parser_version,imported_at,row_count,ignored_count) values (1,'main','2026-12-01.csv','2026-12-01',1,1,'h1',1,1,1,0),(2,'main','2026-12-02.csv','2026-12-02',1,1,'h2',1,1,1,0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "insert into file_player_resources values (1,1,'ore','DIAMOND_ORE',5),(2,1,'ore','DIAMOND_ORE',7),(2,1,'wood','OAK_LOG',20)"); err != nil {
		t.Fatal(err)
	}
	firstSeen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	diamondAt := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, "insert into player_profiles values ('main',1,?)", firstSeen); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "insert into file_player_milestones values (1,1,'FIRST_DIAMOND',?,'minecraft:diamond_ore')", diamondAt); err != nil {
		t.Fatal(err)
	}

	service := New(stats.NewService(db, cfg), importer.NewService(db, cfg, settings.NewService(db, cfg)), time.UTC)

	allRes, err := service.Resources(ctx, "Steve", ResourceInput{ServerID: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if allRes.Scope != "all" || len(allRes.Servers) != 1 {
		t.Fatalf("unexpected resources result: %+v", allRes)
	}
	srv := allRes.Servers[0]
	if srv.Totals["ore"] != 12 || srv.Totals["wood"] != 20 || len(srv.Items) != 2 {
		t.Fatalf("unexpected totals/items: %+v", srv)
	}
	if srv.Items[0].Label != "橡木原木" || srv.Items[1].Label != "钻石矿" {
		t.Fatalf("unexpected labels/sort: %+v", srv.Items)
	}

	rangeRes, err := service.Resources(ctx, "Steve", ResourceInput{
		ServerID: "main",
		Category: "ore",
		FromDate: "2026-12-01",
		ToDate:   "2026-12-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rangeRes.Scope != "range" || rangeRes.Servers[0].Totals["ore"] != 5 {
		t.Fatalf("unexpected range resources: %+v", rangeRes)
	}

	if _, err := service.Resources(ctx, "Steve", ResourceInput{Category: "stone"}); !errors.Is(err, ErrUnknownCategory) {
		t.Fatalf("expected ErrUnknownCategory, got %v", err)
	}

	miles, err := service.Milestones(ctx, "Steve", MilestoneInput{ServerID: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if miles.Servers[0].FirstSeenAt != "2026-12-01 10:00:00" {
		t.Fatalf("unexpected firstSeenAt: %+v", miles.Servers[0])
	}
	var foundDiamond bool
	for _, m := range miles.Servers[0].Milestones {
		if m.Type == "FIRST_DIAMOND" {
			foundDiamond = m.Achieved && m.AchievedAt == "2026-12-01 12:30:00"
		}
	}
	if !foundDiamond {
		t.Fatalf("expected FIRST_DIAMOND achieved: %+v", miles.Servers[0].Milestones)
	}
}
