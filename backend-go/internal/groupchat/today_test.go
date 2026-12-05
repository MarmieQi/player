package groupchat

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTodayMessagesReturnsLatestSortedRowsWithoutCachingSnapshot(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 5, 20, 30, 0, 0, zone)
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, zone)

	chatFile := filepath.Join(t.TempDir(), "2026-12-05.txt")
	content := "" +
		"[2026-12-05 10:00:00] [Server thread/INFO]<Steve> hello morning\n" +
		"[2026-12-05 11:00:00] [Server thread/INFO]<Alex> mining diamonds\n" +
		"[2026-12-05 12:00:00] [Server thread/INFO]<Steve> found diamond\n" +
		"[2026-12-05 13:00:00] [Server thread/INFO]<Steve> going home\n"
	if err := os.WriteFile(chatFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	lifetime, stop := context.WithCancel(context.Background())
	defer stop()
	svc := &QueryService{
		zone: zone,
		files: func(_ context.Context, from, to time.Time) (queryFiles, error) {
			return queryFiles{
				files:   []queryFile{{name: "2026-12-05.txt", path: chatFile, day: day}},
				release: func() {},
			}, nil
		},
		now:       func() time.Time { return now },
		slots:     make(chan struct{}, 2),
		snapshots: map[string]*querySnapshot{},
		lifetime:  lifetime,
		stop:      stop,
	}

	res, err := svc.TodayMessages(context.Background(), "steve", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Date != "2026-12-05" || res.TotalMatched != 3 || res.Returned != 2 || !res.Truncated {
		t.Fatalf("unexpected today messages meta: %+v", res)
	}
	if res.Rows[0] != "[2026-12-05 12:00:00] [Server thread/INFO]<Steve> found diamond" ||
		res.Rows[1] != "[2026-12-05 13:00:00] [Server thread/INFO]<Steve> going home" {
		t.Fatalf("unexpected rows order/content: %+v", res.Rows)
	}
	if len(svc.snapshots) != 0 {
		t.Fatalf("TodayMessages should not pollute pagination snapshot cache, got %d", len(svc.snapshots))
	}

	kwRes, err := svc.TodayMessages(context.Background(), "", "diamond", 10)
	if err != nil {
		t.Fatal(err)
	}
	if kwRes.TotalMatched != 2 || kwRes.Truncated {
		t.Fatalf("unexpected keyword filter result: %+v", kwRes)
	}
}
