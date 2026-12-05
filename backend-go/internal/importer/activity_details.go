package importer

import (
	"bufio"
	"context"
	"os"
	"sort"
	"strings"
	"time"

	"player-stats-backend-go/internal/catalog"
	"player-stats-backend-go/internal/catalog/bedrock"
	"player-stats-backend-go/internal/storage"
)

const (
	maxDetailTopBlocks    = 15
	maxDetailRecentEvents = 20
)

type ActivityDetailsQuery struct {
	ServerID string
	Player   string
	From     time.Time
	To       time.Time
	Block    string
	Action   string
}

type BlockCountItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Broken int64  `json:"broken,omitempty"`
	Placed int64  `json:"placed,omitempty"`
	Count  int64  `json:"count,omitempty"`
}

type HourCountItem struct {
	Hour  string `json:"hour"`
	Count int64  `json:"count"`
}

type DesensitizedEvent struct {
	Date      string `json:"date"`
	Time      string `json:"time"`
	Action    string `json:"action"`
	Dimension string `json:"dimension,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

type ActivityDetailsResult struct {
	CoveredDates   []string
	MissingDates   []string
	MatchedRows    int64
	ActionCounts   map[string]int64
	Dimensions     map[string]int64
	HourlyActivity []HourCountItem
	TopBroken      []BlockCountItem
	TopPlaced      []BlockCountItem
	MatchedBlocks  []BlockCountItem
	RecentEvents   []DesensitizedEvent
}

// ActivityDetails scans archived CSV files and today's live snapshot in a single streaming pass,
// stripping coordinates and /w whisper commands.
func (s *Service) ActivityDetails(ctx context.Context, query ActivityDetailsQuery) (ActivityDetailsResult, error) {
	source, ok := s.sourceByID(ctx, query.ServerID)
	if !ok {
		return emptyDetailsResult(query.From, query.To), nil
	}

	today := storage.Date(time.Now().In(s.cfg.Location))
	fromStr := storage.Date(query.From)
	toStr := storage.Date(query.To)

	filesByDate := make(map[string][]string)
	local, err := s.localFiles(source)
	if err != nil {
		return ActivityDetailsResult{}, err
	}
	for _, file := range local {
		date := extractLogDate(file.FileName, s.cfg.Location)
		if date == nil {
			continue
		}
		day := storage.Date(*date)
		if day < fromStr || day > toStr || day >= today || file.Size == 0 {
			continue
		}
		filesByDate[day] = append(filesByDate[day], file.Path)
	}

	if toStr >= today && fromStr <= today {
		lease, err := s.acquireActivitySnapshot(ctx, source, today)
		if err == nil && lease != nil {
			defer lease.Release()
			if lease.entry.day == today {
				for _, file := range lease.Files {
					if file.Size > 0 {
						filesByDate[today] = append(filesByDate[today], file.Path)
					}
				}
			}
		} else if ctx.Err() != nil {
			return ActivityDetailsResult{}, ctx.Err()
		}
	}

	agg := newDetailsAggregator(query)
	var coveredDates, missingDates []string
	for day := query.From; !day.After(query.To); day = day.AddDate(0, 0, 1) {
		dayStr := storage.Date(day)
		paths := filesByDate[dayStr]
		if len(paths) == 0 {
			missingDates = append(missingDates, dayStr)
			continue
		}
		coveredDates = append(coveredDates, dayStr)
		sort.Strings(paths)
		for _, path := range paths {
			if err := agg.scanFile(ctx, path, dayStr); err != nil {
				return ActivityDetailsResult{}, err
			}
		}
	}

	return agg.build(coveredDates, missingDates), nil
}

type detailsAggregator struct {
	foldedPlayer string
	actionFilter string
	blockQuery   string
	blockIDs     map[string]struct{}

	matchedRows  int64
	actionCounts map[string]int64
	dimensions   map[string]int64
	hourly       [24]int64
	brokenByID   map[string]int64
	placedByID   map[string]int64
	matchedByID  map[string][2]int64 // [0]=broken, [1]=placed
	ring         [maxDetailRecentEvents]DesensitizedEvent
	ringCount    int
}

func newDetailsAggregator(query ActivityDetailsQuery) *detailsAggregator {
	trimmedBlock := strings.TrimSpace(query.Block)
	return &detailsAggregator{
		foldedPlayer: storage.Fold(query.Player),
		actionFilter: strings.TrimSpace(query.Action),
		blockQuery:   trimmedBlock,
		blockIDs:     bedrock.MatchIdentifiers(trimmedBlock),
		actionCounts: make(map[string]int64),
		dimensions:   make(map[string]int64),
		brokenByID:   make(map[string]int64),
		placedByID:   make(map[string]int64),
		matchedByID:  make(map[string][2]int64),
	}
}

func (a *detailsAggregator) scanFile(ctx context.Context, path, expectedDay string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := strings.TrimRight(scanner.Text(), "\r\n")
		if strings.TrimSpace(line) == "" {
			continue
		}
		columns := splitPrefix(line)
		if isHeader(columns) {
			continue
		}
		day := strings.TrimSpace(stripBOM(valueAt(columns, 0)))
		if day != expectedDay {
			continue
		}
		if storage.Fold(playerName(columns)) != a.foldedPlayer {
			continue
		}

		action := strings.TrimSpace(valueAt(columns, 3))
		detail1 := strings.TrimSpace(valueAt(columns, 12))
		detail2 := strings.TrimSpace(valueAt(columns, 13))

		// Hide /w and equivalent private whisper commands entirely.
		if action == "执行命令" && (isWhisperCommand(detail1) || isWhisperCommand(detail2)) {
			continue
		}
		if a.actionFilter != "" && action != a.actionFilter {
			continue
		}

		blockID, blockMatched := a.matchBlock(detail1, detail2)
		if a.blockQuery != "" && !blockMatched {
			continue
		}

		a.matchedRows++
		if action != "" {
			a.actionCounts[action]++
		}
		dim := strings.TrimSpace(valueAt(columns, 7))
		if dim != "" && dim != "-" {
			a.dimensions[dim]++
		}

		timeStr := strings.TrimSpace(valueAt(columns, 1))
		if hour, ok := parseHour(timeStr); ok {
			a.hourly[hour]++
		}

		parsedAction := parseAction(action)
		if detail1 != "" && detail1 != "-" {
			switch parsedAction {
			case "DESTROY_BLOCK":
				a.brokenByID[blockID]++
				if a.blockQuery != "" {
					pair := a.matchedByID[blockID]
					pair[0]++
					a.matchedByID[blockID] = pair
				}
			case "PLACE_BLOCK":
				a.placedByID[blockID]++
				if a.blockQuery != "" {
					pair := a.matchedByID[blockID]
					pair[1]++
					a.matchedByID[blockID] = pair
				}
			default:
				if a.blockQuery != "" {
					if _, exists := a.matchedByID[blockID]; !exists {
						a.matchedByID[blockID] = [2]int64{}
					}
				}
			}
		}

		a.pushEvent(DesensitizedEvent{
			Date:      day,
			Time:      timeStr,
			Action:    action,
			Dimension: dimOrEmpty(dim),
			Detail:    formatDetailDisplay(detail1, detail2),
		})
	}
	return scanner.Err()
}

func (a *detailsAggregator) matchBlock(detail1, detail2 string) (string, bool) {
	norm := catalog.NormalizeBlockID(detail1)
	if norm == "" {
		norm = detail1
	}
	if a.blockQuery == "" {
		return norm, true
	}
	if len(a.blockIDs) > 0 {
		_, ok := a.blockIDs[norm]
		return norm, ok
	}
	needle := strings.ToLower(a.blockQuery)
	if strings.Contains(strings.ToLower(detail1), needle) || strings.Contains(strings.ToLower(detail2), needle) {
		return norm, true
	}
	return norm, false
}

func (a *detailsAggregator) pushEvent(ev DesensitizedEvent) {
	a.ring[a.ringCount%maxDetailRecentEvents] = ev
	a.ringCount++
}

func (a *detailsAggregator) build(coveredDates, missingDates []string) ActivityDetailsResult {
	if coveredDates == nil {
		coveredDates = []string{}
	}
	if missingDates == nil {
		missingDates = []string{}
	}

	hourly := make([]HourCountItem, 0, 24)
	for h := 0; h < 24; h++ {
		if a.hourly[h] > 0 {
			hourly = append(hourly, HourCountItem{
				Hour:  twoDigits(h),
				Count: a.hourly[h],
			})
		}
	}

	totalEvents := a.ringCount
	if totalEvents > maxDetailRecentEvents {
		totalEvents = maxDetailRecentEvents
	}
	recent := make([]DesensitizedEvent, 0, totalEvents)
	for i := 0; i < totalEvents; i++ {
		idx := (a.ringCount - 1 - i) % maxDetailRecentEvents
		recent = append(recent, a.ring[idx])
	}

	res := ActivityDetailsResult{
		CoveredDates:   coveredDates,
		MissingDates:   missingDates,
		MatchedRows:    a.matchedRows,
		ActionCounts:   a.actionCounts,
		Dimensions:     a.dimensions,
		HourlyActivity: hourly,
		RecentEvents:   recent,
	}
	if a.blockQuery != "" {
		res.MatchedBlocks = buildMatchedBlocks(a.matchedByID)
	} else {
		res.TopBroken = topBlocks(a.brokenByID, maxDetailTopBlocks)
		res.TopPlaced = topBlocks(a.placedByID, maxDetailTopBlocks)
	}
	return res
}

func emptyDetailsResult(from, to time.Time) ActivityDetailsResult {
	missing := []string{}
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		missing = append(missing, storage.Date(day))
	}
	return ActivityDetailsResult{
		CoveredDates:   []string{},
		MissingDates:   missing,
		ActionCounts:   map[string]int64{},
		Dimensions:     map[string]int64{},
		HourlyActivity: []HourCountItem{},
		RecentEvents:   []DesensitizedEvent{},
	}
}

func isWhisperCommand(raw string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return false
	}
	prefixes := []string{"/w", "/tell", "/msg", "/whisper", "/r", "/reply", "/minecraft:w", "/minecraft:tell", "/minecraft:msg"}
	for _, p := range prefixes {
		if trimmed == p || strings.HasPrefix(trimmed, p+" ") {
			return true
		}
	}
	return false
}

func parseHour(timeStr string) (int, bool) {
	if len(timeStr) < 2 || timeStr[0] < '0' || timeStr[0] > '9' || timeStr[1] < '0' || timeStr[1] > '9' {
		return 0, false
	}
	hour := int(timeStr[0]-'0')*10 + int(timeStr[1]-'0')
	if hour < 0 || hour > 23 {
		return 0, false
	}
	return hour, true
}

func twoDigits(v int) string {
	return string([]byte{byte('0' + v/10), byte('0' + v%10)})
}

func dimOrEmpty(dim string) string {
	if dim == "-" {
		return ""
	}
	return dim
}

func formatDetailDisplay(detail1, detail2 string) string {
	label := detail1
	if name, ok := bedrock.Lookup(detail1); ok {
		label = name
	}
	if detail1 == "-" {
		label = ""
	}
	if detail2 != "" && detail2 != "-" {
		d2 := detail2
		if name, ok := bedrock.Lookup(detail2); ok {
			d2 = name
		}
		if label == "" {
			return truncateRunes(d2, 120)
		}
		return truncateRunes(label+" ("+d2+")", 120)
	}
	return truncateRunes(label, 120)
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

func topBlocks(counts map[string]int64, limit int) []BlockCountItem {
	items := make([]BlockCountItem, 0, len(counts))
	for id, count := range counts {
		name := id
		if label, ok := bedrock.Lookup(id); ok {
			name = label
		}
		items = append(items, BlockCountItem{ID: id, Name: name, Count: count})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Count != items[j].Count {
			return items[i].Count > items[j].Count
		}
		return items[i].ID < items[j].ID
	})
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

func buildMatchedBlocks(counts map[string][2]int64) []BlockCountItem {
	items := make([]BlockCountItem, 0, len(counts))
	for id, pair := range counts {
		name := id
		if label, ok := bedrock.Lookup(id); ok {
			name = label
		}
		items = append(items, BlockCountItem{
			ID:     id,
			Name:   name,
			Broken: pair[0],
			Placed: pair[1],
			Count:  pair[0] + pair[1],
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Count != items[j].Count {
			return items[i].Count > items[j].Count
		}
		return items[i].ID < items[j].ID
	})
	if len(items) > maxDetailTopBlocks {
		items = items[:maxDetailTopBlocks]
	}
	return items
}
