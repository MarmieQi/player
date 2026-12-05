package activity

import (
	"context"
	"errors"
	"strings"
	"time"

	"player-stats-backend-go/internal/importer"
	"player-stats-backend-go/internal/storage"
)

var (
	ErrRequireSingleServer = errors.New("明细查询必须指定单个服务器：main 或 sub")
	ErrDetailRangeTooWide  = errors.New("明细查询日期跨度最多支持连续 7 天且不能查询未来")
)

type DetailsInput struct {
	ServerID string `json:"serverId" jsonschema:"必填，main（主服）或 sub（生电服）"`
	FromDate string `json:"fromDate,omitempty" jsonschema:"服务器时区起始日期 YYYY-MM-DD，省略时使用另一端或今天"`
	ToDate   string `json:"toDate,omitempty" jsonschema:"服务器时区结束日期 YYYY-MM-DD，包含当天，最多连续 7 天"`
	Block    string `json:"block,omitempty" jsonschema:"可选，按方块中文名、英文 ID 或关键字过滤（如 黑曜石、钻石矿、obsidian）"`
	Action   string `json:"action,omitempty" jsonschema:"可选，按行为过滤（如 破坏方块、放置方块、放入容器、从容器取出）"`
}

type DetailsResult struct {
	ServerID       string                       `json:"serverId"`
	PlayerID       string                       `json:"playerId"`
	Timezone       string                       `json:"timezone"`
	FromDate       string                       `json:"fromDate"`
	ToDate         string                       `json:"toDate"`
	BlockFilter    string                       `json:"blockFilter,omitempty"`
	ActionFilter   string                       `json:"actionFilter,omitempty"`
	CoveredDates   []string                     `json:"coveredDates"`
	MissingDates   []string                     `json:"missingDates"`
	MatchedRows    int64                        `json:"matchedRows"`
	ActionCounts   map[string]int64             `json:"actionCounts"`
	Dimensions     map[string]int64             `json:"dimensions"`
	HourlyActivity []importer.HourCountItem     `json:"hourlyActivity"`
	TopBroken      []importer.BlockCountItem    `json:"topBroken,omitempty"`
	TopPlaced      []importer.BlockCountItem    `json:"topPlaced,omitempty"`
	MatchedBlocks  []importer.BlockCountItem    `json:"matchedBlocks,omitempty"`
	RecentEvents   []importer.DesensitizedEvent `json:"recentEvents"`
}

func (s *Service) Details(ctx context.Context, player string, input DetailsInput) (DetailsResult, error) {
	serverID := strings.TrimSpace(input.ServerID)
	if serverID != "main" && serverID != "sub" {
		return DetailsResult{}, ErrRequireSingleServer
	}
	today := storage.Date(time.Now().In(s.location))
	from, to, err := detailDates(input.FromDate, input.ToDate, today, s.location)
	if err != nil {
		return DetailsResult{}, err
	}

	raw, err := s.live.ActivityDetails(ctx, importer.ActivityDetailsQuery{
		ServerID: serverID,
		Player:   player,
		From:     from,
		To:       to,
		Block:    input.Block,
		Action:   input.Action,
	})
	if err != nil {
		return DetailsResult{}, err
	}
	return DetailsResult{
		ServerID:       serverID,
		PlayerID:       player,
		Timezone:       s.location.String(),
		FromDate:       storage.Date(from),
		ToDate:         storage.Date(to),
		BlockFilter:    strings.TrimSpace(input.Block),
		ActionFilter:   strings.TrimSpace(input.Action),
		CoveredDates:   raw.CoveredDates,
		MissingDates:   raw.MissingDates,
		MatchedRows:    raw.MatchedRows,
		ActionCounts:   raw.ActionCounts,
		Dimensions:     raw.Dimensions,
		HourlyActivity: raw.HourlyActivity,
		TopBroken:      raw.TopBroken,
		TopPlaced:      raw.TopPlaced,
		MatchedBlocks:  raw.MatchedBlocks,
		RecentEvents:   raw.RecentEvents,
	}, nil
}

func detailDates(fromRaw, toRaw, today string, loc *time.Location) (time.Time, time.Time, error) {
	fromStr := strings.TrimSpace(fromRaw)
	toStr := strings.TrimSpace(toRaw)
	if fromStr == "" {
		fromStr = toStr
	}
	if fromStr == "" {
		fromStr = today
	}
	if toStr == "" {
		toStr = fromStr
	}
	from, errFrom := time.ParseInLocation(DateLayout, fromStr, loc)
	to, errTo := time.ParseInLocation(DateLayout, toStr, loc)
	if errFrom != nil || errTo != nil || storage.Date(from) != fromStr || storage.Date(to) != toStr || to.Before(from) || toStr > today {
		return time.Time{}, time.Time{}, ErrDetailRangeTooWide
	}
	if to.After(from.AddDate(0, 0, 6)) {
		return time.Time{}, time.Time{}, ErrDetailRangeTooWide
	}
	return from, to, nil
}
