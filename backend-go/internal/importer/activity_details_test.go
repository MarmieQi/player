package importer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"player-stats-backend-go/internal/config"
	"player-stats-backend-go/internal/settings"
	"player-stats-backend-go/internal/storage"
)

func TestActivityDetailsFiltersWhispersStripsCoordinatesAndMatchesBlocks(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	mainDir := filepath.Join(dataDir, "main")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	csvContent := strings.Join([]string{
		"date,time,player,action,x,y,z,dimension,x2,y2,z2,dimension2,detail1,detail2",
		"2026-12-01,20:10:00,Steve,破坏方块,123,12,-456,主世界,-,-,-,-,minecraft:diamond_ore,-",
		"2026-12-01,20:11:00,Steve,破坏方块,124,-30,-457,主世界,-,-,-,-,minecraft:deepslate_diamond_ore,-",
		"2026-12-01,20:12:00,Steve,放入容器,100,64,200,主世界,-,-,-,-,minecraft:chest,minecraft:diamond",
		"2026-12-01,20:13:00,Steve,执行命令,100,64,200,主世界,-,-,-,-,/w Alex secret base at 100 200,-",
		"2026-12-01,20:14:00,Steve,执行命令,100,64,200,主世界,-,-,-,-,/home,-",
		"2026-12-01,20:15:00,Other,破坏方块,999,64,999,下界,-,-,-,-,minecraft:ancient_debris,-",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(mainDir, "player_actions_2026-12-01.csv"), []byte(csvContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		DatabasePath:             filepath.Join(t.TempDir(), "player.db"),
		Location:                 time.UTC,
		LogArchiveDirectory:      dataDir,
		LiveLogSnapshotDirectory: t.TempDir(),
		MainName:                 "主服",
		MainDirectory:            mainDir,
		MainFileGlob:             "player_actions_*.csv",
		MainEnabled:              true,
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
	svc := NewService(db, cfg, settings.NewService(db, cfg))

	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	allRes, err := svc.ActivityDetails(ctx, ActivityDetailsQuery{
		ServerID: "main",
		Player:   "Steve",
		From:     day,
		To:       day,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 5 Steve rows minus 1 /w command = 4 matched rows.
	if allRes.MatchedRows != 4 || allRes.ActionCounts["执行命令"] != 1 || allRes.ActionCounts["放入容器"] != 1 {
		t.Fatalf("unexpected action counts: %+v", allRes)
	}
	rawJSON, err := json.Marshal(allRes)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "secret base") || strings.Contains(string(rawJSON), "123") || strings.Contains(string(rawJSON), "-456") {
		t.Fatalf("sensitive whisper or coordinates leaked into JSON: %s", string(rawJSON))
	}

	blockRes, err := svc.ActivityDetails(ctx, ActivityDetailsQuery{
		ServerID: "main",
		Player:   "Steve",
		From:     day,
		To:       day,
		Block:    "钻石矿",
	})
	if err != nil {
		t.Fatal(err)
	}
	if blockRes.MatchedRows != 2 || len(blockRes.MatchedBlocks) != 2 {
		t.Fatalf("expected 2 diamond ore variants matched, got: %+v", blockRes)
	}
}
