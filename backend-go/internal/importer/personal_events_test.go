package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersonalEventCSVUsesExactNameAndDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.csv")
	content := "date,time,player,action\n" +
		"2026-12-05,09:00:00,Steve2,破坏方块\n" +
		"2026-12-04,09:00:00,Steve,放置方块\n" +
		"2026-12-05,09:00:00,STEVE,放置方块,-,-,-,-,-,-,-,-,stone,detail,with,commas\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	var rows []LogQueryRow
	readErr, visitErr := scanPersonalEvents(context.Background(), RemoteLogFile{Path: path, Size: int64(len(content))}, "2026-12-05", "Steve",
		func(row LogQueryRow) error { rows = append(rows, row); return nil })
	if readErr != nil || visitErr != nil || len(rows) != 1 || rows[0].Detail2 != "detail,with,commas" {
		t.Fatalf("unexpected CSV scan: %v, %v, %+v", readErr, visitErr, rows)
	}
	stop := errors.New("output limit")
	_, visitErr = scanPersonalEvents(context.Background(), RemoteLogFile{Path: path, Size: int64(len(content))}, "2026-12-05", "Steve",
		func(row LogQueryRow) error { return stop })
	if !errors.Is(visitErr, stop) {
		t.Fatalf("callback error lost: %v", visitErr)
	}
}

func TestOwnershipProofOnlyAcceptsBoundedMatchingJSON(t *testing.T) {
	if !matchesOwnershipProof(strings.NewReader(`{"player":"STEVE"}`), "Steve") ||
		matchesOwnershipProof(strings.NewReader(`{"player":"Steve2"}`), "Steve") ||
		matchesOwnershipProof(strings.NewReader("2026-12-05,09:00:00,Steve,playerverify"), "Steve") ||
		matchesOwnershipProof(strings.NewReader(`{"player":"Steve"}`+strings.Repeat(" ", 1025)), "Steve") {
		t.Fatal("ownership proof accepted an invalid player, source format or size")
	}
}
