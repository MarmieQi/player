package stats

import (
	"context"
	"database/sql"
	"time"

	"player-stats-backend-go/internal/storage"
)

type Counts struct {
	Broken int64 `json:"broken"`
	Placed int64 `json:"placed"`
}

type ActivityDay struct {
	Date          string     `json:"date"`
	Source        string     `json:"source"`
	Counts        *Counts    `json:"counts"`
	LatestEventAt *time.Time `json:"latestEventAt,omitempty"`
}

// ArchivedActivity distinguishes missing dates from imported dates on which
// the exact account has no recorded actions.
func (s *Service) ArchivedActivity(ctx context.Context, serverID, player string, from, to time.Time) (map[string]Counts, error) {
	rows, err := s.db.QueryContext(ctx, `
        SELECT covered.log_date, COALESCE(stats.broken_count, 0), COALESCE(stats.placed_count, 0)
        FROM (
            SELECT DISTINCT log_date
            FROM import_files
            WHERE source_id = ? AND log_date BETWEEN ? AND ?
        ) covered
        LEFT JOIN players ON players.account_key = ?
        LEFT JOIN player_daily_stats stats ON stats.source_id = ?
            AND stats.player_id = players.id AND stats.stat_date = covered.log_date`,
		serverID, storage.Date(from), storage.Date(to), storage.Fold(player), serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]Counts)
	for rows.Next() {
		var date string
		var counts Counts
		if err := rows.Scan(&date, &counts.Broken, &counts.Placed); err != nil {
			return nil, err
		}
		result[date] = counts
	}
	return result, rows.Err()
}

// ArchivedActivitySummary reads one player's aggregate and the archive coverage
// before today. Its result size is independent of the history length.
type ArchivedActivitySummary struct {
	Counts      *Counts
	FirstDate   string
	LastDate    string
	CoveredDays int
	MissingDays int
}

func (s *Service) ActivityHistory(ctx context.Context, serverID, player, today string) (ArchivedActivitySummary, error) {
	var summary ArchivedActivitySummary
	var totals Counts
	err := s.db.QueryRowContext(ctx, `
        WITH coverage AS (
            SELECT min(log_date) AS first_date, max(log_date) AS last_date,
                   count(DISTINCT log_date) AS day_count
            FROM import_files WHERE source_id = ? AND log_date < ?
        ), totals AS (
            SELECT coalesce(sum(d.broken_count), 0) AS broken, coalesce(sum(d.placed_count), 0) AS placed
            FROM players AS p JOIN player_daily_stats AS d ON d.player_id = p.id
            WHERE p.account_key = ? AND d.source_id = ? AND d.stat_date < ?
        )
        SELECT coalesce(first_date, ''), coalesce(last_date, ''), day_count,
               coalesce(CAST(julianday(last_date) - julianday(first_date) AS INTEGER) + 1 - day_count, 0),
               broken, placed
        FROM coverage, totals`, serverID, today, storage.Fold(player), serverID, today).Scan(
		&summary.FirstDate, &summary.LastDate, &summary.CoveredDays, &summary.MissingDays,
		&totals.Broken, &totals.Placed)
	if err == nil && summary.CoveredDays > 0 {
		summary.Counts = &totals
	}
	return summary, err
}

type ResourceCount struct {
	Category string
	Type     string
	Count    int64
}

type MilestoneRecord struct {
	FirstSeenAt time.Time
	Detail      string
}

// ArchivedResources sums imported resource counts for one player on one server.
// Empty fromDate and toDate query all imported files.
func (s *Service) ArchivedResources(ctx context.Context, serverID, player, fromDate, toDate, category string) ([]ResourceCount, error) {
	query := `
        SELECT r.category, r.resource_type, COALESCE(SUM(r.resource_count), 0)
        FROM players p
        JOIN file_player_resources r ON r.player_id = p.id
        JOIN import_files f ON f.id = r.file_id
        WHERE p.account_key = ? AND f.source_id = ?`
	args := []any{storage.Fold(player), serverID}
	if fromDate != "" && toDate != "" {
		query += ` AND f.log_date BETWEEN ? AND ?`
		args = append(args, fromDate, toDate)
	}
	if category != "" && category != "all" {
		query += ` AND r.category = ?`
		args = append(args, category)
	}
	query += ` GROUP BY r.category, r.resource_type`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []ResourceCount
	for rows.Next() {
		var item ResourceCount
		if err := rows.Scan(&item.Category, &item.Type, &item.Count); err != nil {
			return nil, err
		}
		if item.Count > 0 {
			result = append(result, item)
		}
	}
	return result, rows.Err()
}

// PlayerMilestones returns the player's first seen timestamp and earliest milestone records on one server.
func (s *Service) PlayerMilestones(ctx context.Context, serverID, player string) (*time.Time, map[string]MilestoneRecord, error) {
	folded := storage.Fold(player)

	var firstSeen *time.Time
	var profileTime time.Time
	err := s.db.QueryRowContext(ctx, `
        SELECT pr.first_seen_at
        FROM players p
        JOIN player_profiles pr ON pr.player_id = p.id
        WHERE p.account_key = ? AND pr.source_id = ?`,
		folded, serverID).Scan(&profileTime)
	if err != nil && err != sql.ErrNoRows {
		return nil, nil, err
	}
	if err == nil {
		firstSeen = &profileTime
	}

	rows, err := s.db.QueryContext(ctx, `
        SELECT m.milestone_type, MIN(m.first_seen_at), COALESCE(m.detail, '')
        FROM players p
        JOIN file_player_milestones m ON m.player_id = p.id
        JOIN import_files f ON f.id = m.file_id
        WHERE p.account_key = ? AND f.source_id = ?
        GROUP BY m.milestone_type`,
		folded, serverID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	records := make(map[string]MilestoneRecord)
	for rows.Next() {
		var typ string
		var rec MilestoneRecord
		if err := rows.Scan(&typ, &rec.FirstSeenAt, &rec.Detail); err != nil {
			return nil, nil, err
		}
		records[typ] = rec
	}
	return firstSeen, records, rows.Err()
}
