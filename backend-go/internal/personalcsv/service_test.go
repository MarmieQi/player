package personalcsv

import (
	"context"
	"encoding/csv"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"player-stats-backend-go/internal/config"
	"player-stats-backend-go/internal/importer"
	"player-stats-backend-go/internal/storage"
)

type sourceStub struct {
	proofs map[string]string
}

func (s sourceStub) CheckOwnershipProof(_ context.Context, server, player, code string) (bool, error) {
	return s.proofs[server+":"+code] == player, nil
}

func (s sourceStub) VisitPersonalEvents(ctx context.Context, server, player string, from, to time.Time, visit func(importer.LogQueryRow) error) (importer.EventCoverage, error) {
	for n := 0; n < 16; n++ {
		if err := visit(importer.LogQueryRow{Date: to.Format(formatDate), Time: "01:02:03",
			PlayerName: player, Action: "破坏方块", X: "-10", Detail1: "=HYPERLINK(1)", Detail2: "原始,内容"}); err != nil {
			return importer.EventCoverage{}, err
		}
	}
	return importer.EventCoverage{MissingDates: []string{from.Format(formatDate)}}, nil
}

func TestOwnershipPreviewAndExport(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{DatabasePath: filepath.Join(t.TempDir(), "test.db"), Location: time.UTC}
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
	src := sourceStub{proofs: make(map[string]string)}
	service, err := New(db, src, time.UTC, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	alice := Subject{Actor: "alice", Player: "Steve"}
	bob := Subject{Actor: "bob", Player: "Steve"}
	request := Range{Server: "main"}
	if _, err := service.Search(ctx, alice, request); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("legacy binding: %v", err)
	}

	challenge, err := service.Begin(ctx, alice, "main")
	if err != nil {
		t.Fatal(err)
	}
	src.proofs["sub:"+challenge.Code] = "Steve"
	if err := service.Confirm(ctx, alice, "main", challenge.Code); !errors.Is(err, ErrProof) {
		t.Fatalf("wrong server: %v", err)
	}
	src.proofs["main:"+challenge.Code] = "Other"
	if err := service.Confirm(ctx, alice, "main", challenge.Code); !errors.Is(err, ErrProof) {
		t.Fatalf("wrong game account: %v", err)
	}
	src.proofs["main:"+challenge.Code] = "Steve"
	if err := service.Confirm(ctx, bob, "main", challenge.Code); !errors.Is(err, ErrProof) {
		t.Fatalf("wrong actor: %v", err)
	}
	if err := service.Confirm(ctx, alice, "main", challenge.Code); err != nil {
		t.Fatal(err)
	}
	if err := service.Confirm(ctx, alice, "main", challenge.Code); !errors.Is(err, ErrProof) {
		t.Fatalf("replay: %v", err)
	}

	result, err := service.Search(ctx, alice, request)
	if err != nil {
		t.Fatal(err)
	}
	from, _ := time.Parse(formatDate, result.From)
	to, _ := time.Parse(formatDate, result.To)
	if result.Count != 16 || len(result.Rows) != 10 || len(result.MissingDates) != 1 || to.Sub(from) != 29*24*time.Hour {
		t.Fatalf("wrong default/preview: %+v", result)
	}
	if _, err := service.Search(ctx, alice, Range{Server: "main", Days: 91}); !errors.Is(err, ErrRange) {
		t.Fatalf("window cap: %v", err)
	}
	if _, err := service.Search(ctx, alice, Range{Server: "sub"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("per-server scope: %v", err)
	}

	job, err := service.StartExport(ctx, alice, Range{Server: "main", Days: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Status(ctx, bob, job.ID); !errors.Is(err, ErrMissing) {
		t.Fatalf("foreign status: %v", err)
	}
	if _, err := service.Download(ctx, bob, job.ID); !errors.Is(err, ErrMissing) {
		t.Fatalf("foreign download: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for job.State == "running" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
		job, err = service.Status(ctx, alice, job.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if job.State != "ready" || job.Rows != 16 {
		t.Fatalf("export not ready: %+v", job)
	}
	file, err := service.Download(ctx, alice, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(file).ReadAll()
	file.Close()
	if err != nil || len(rows) != 17 || rows[1][5] != "-10" ||
		!strings.HasPrefix(rows[1][13], "'=") || rows[1][14] != "原始,内容" {
		t.Fatalf("bad export: %v / %+v", err, rows)
	}

	replacement, err := service.Begin(ctx, bob, "main")
	if err != nil {
		t.Fatal(err)
	}
	src.proofs["main:"+replacement.Code] = "Steve"
	if err := service.Confirm(ctx, bob, "main", replacement.Code); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Download(ctx, alice, job.ID); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("old owner download: %v", err)
	}
}
