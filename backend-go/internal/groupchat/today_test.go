package groupchat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTodayMessagesSupportsTimeWindowPaginationByteBudgetAndCompactFormat(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 5, 20, 30, 0, 0, zone)
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, zone)

	chatFile := filepath.Join(t.TempDir(), "2026-12-05.txt")
	content := "" +
		"[2026-12-05 10:00:00] [Server thread/INFO]<Steve> hello morning\n" +
		"[2026-12-05 11:00:00] [Server thread/INFO]<Alex> mining diamonds\n" +
		"[2026-12-05 12:00:00] [Server thread/INFO]<Steve> found diamond\n" +
		"[2026-12-05 13:00:00] [Server thread/INFO]<Steve> going home\n" +
		"unformatted system notice\n"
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

	// Page 1 of Steve's messages with limit=2 should return the latest 2 in compact format.
	p1, err := svc.TodayMessages(context.Background(), TodayMessagesRequest{Player: "steve", Page: 1, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if p1.Date != "2026-12-05" || p1.TotalMatched != 3 || p1.TotalPages != 2 || p1.Returned != 2 || !p1.HasMore || !p1.Truncated {
		t.Fatalf("unexpected page 1 meta: %+v", p1)
	}
	if p1.Rows[0] != "12:00:00 <Steve> found diamond" || p1.Rows[1] != "13:00:00 <Steve> going home" {
		t.Fatalf("unexpected compact rows on page 1: %+v", p1.Rows)
	}

	// Page 2 should walk backwards to the earliest message.
	p2, err := svc.TodayMessages(context.Background(), TodayMessagesRequest{Player: "steve", Page: 2, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if p2.Returned != 1 || p2.HasMore || !p2.Truncated || p2.Rows[0] != "10:00:00 <Steve> hello morning" {
		t.Fatalf("unexpected page 2 result: %+v", p2)
	}

	// Time window filter 11:30 - 12:30.
	winRes, err := svc.TodayMessages(context.Background(), TodayMessagesRequest{FromTime: "11:30", ToTime: "12:30"})
	if err != nil {
		t.Fatal(err)
	}
	if winRes.TotalMatched != 1 || winRes.Rows[0] != "12:00:00 <Steve> found diamond" {
		t.Fatalf("unexpected time window result: %+v", winRes)
	}

	// Invalid time format should return 400.
	if _, err := svc.TodayMessages(context.Background(), TodayMessagesRequest{FromTime: "25:99"}); err == nil {
		t.Fatalf("expected invalid time error")
	}

	// Byte budget check: create large messages exceeding 24KB.
	bigFile := filepath.Join(t.TempDir(), "2026-12-05.txt")
	bigLine := "[2026-12-05 14:00:00] [Server thread/INFO]<Steve> " + strings.Repeat("x", 10*1024) + "\n"
	if err := os.WriteFile(bigFile, []byte(strings.Repeat(bigLine, 4)), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.files = func(_ context.Context, from, to time.Time) (queryFiles, error) {
		return queryFiles{
			files:   []queryFile{{name: "2026-12-05.txt", path: bigFile, day: day}},
			release: func() {},
		}, nil
	}
	budgetRes, err := svc.TodayMessages(context.Background(), TodayMessagesRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if budgetRes.Returned != 2 || !budgetRes.HasMore {
		t.Fatalf("expected 24KB byte budget to cap 10KB lines at 2 rows, got %+v", budgetRes)
	}
	if len(svc.snapshots) != 0 {
		t.Fatalf("TodayMessages should not pollute pagination snapshot cache, got %d", len(svc.snapshots))
	}
}
