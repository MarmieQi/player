package stats

import (
	"context"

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
