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

func TestDetailsValidationEnforcesSingleServerAndSevenDays(t *testing.T) {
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
	svc := New(stats.NewService(db, cfg), importer.NewService(db, cfg, settings.NewService(db, cfg)), time.UTC)

	if _, err := svc.Details(ctx, "Steve", DetailsInput{ServerID: "all"}); !errors.Is(err, ErrRequireSingleServer) {
		t.Fatalf("expected ErrRequireSingleServer, got %v", err)
	}
	today := time.Now().UTC()
	eightDaysAgo := storage.Date(today.AddDate(0, 0, -7))
	if _, err := svc.Details(ctx, "Steve", DetailsInput{
		ServerID: "main",
		FromDate: eightDaysAgo,
		ToDate:   storage.Date(today),
	}); !errors.Is(err, ErrDetailRangeTooWide) {
		t.Fatalf("expected ErrDetailRangeTooWide for 8 days, got %v", err)
	}

	sixDaysAgo := storage.Date(today.AddDate(0, 0, -6))
	res, err := svc.Details(ctx, "Steve", DetailsInput{
		ServerID: "main",
		FromDate: sixDaysAgo,
		ToDate:   storage.Date(today),
	})
	if err != nil {
		t.Fatalf("expected 7-day range to succeed, got %v", err)
	}
	if len(res.MissingDates) != 7 {
		t.Fatalf("expected 7 missing dates on empty db, got %d", len(res.MissingDates))
	}
}
