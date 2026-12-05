package groupchat

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"player-stats-backend-go/internal/apitype"
	"player-stats-backend-go/internal/auth"
)

const (
	queryTTL         = 10 * time.Minute
	maxQueryBytes    = 128 << 20
	maxResultBytes   = 16 << 20
	maxCacheBytes    = 64 << 20
	maxQueryRows     = 100000
	todayChatMaxRows = 200
	todayChatMaxByte = 24 << 10
)

type QueryRequest struct {
	FromDate  string `json:"fromDate"`
	ToDate    string `json:"toDate"`
	Player    string `json:"player"`
	Keyword   string `json:"keyword"`
	SortOrder string `json:"sortOrder"`
}
type QueryPage struct {
	SnapshotID   string            `json:"snapshotId"`
	CreatedAt    time.Time         `json:"createdAt"`
	ExpiresAt    time.Time         `json:"expiresAt"`
	Total        int               `json:"total"`
	Page         int               `json:"page"`
	PageSize     int               `json:"pageSize"`
	SortOrder    apitype.SortOrder `json:"sortOrder"`
	Rows         []string          `json:"rows"`
	Players      []string          `json:"players"`
	MissingDates []string          `json:"missingDates"`
}
type chatRow struct {
	raw   string
	at    time.Time
	order int
}
type querySnapshot struct {
	id               string
	created, expires time.Time
	rows             []chatRow
	players, missing []string
	bytes            int
}
type QueryService struct {
	zone      *time.Location
	files     func(context.Context, time.Time, time.Time) (queryFiles, error)
	now       func() time.Time
	slots     chan struct{}
	mu        sync.Mutex
	snapshots map[string]*querySnapshot
	lifetime  context.Context
	stop      context.CancelFunc
	closed    bool
}

func NewQueryService(copy *CopyService, zone *time.Location) *QueryService {
	if zone == nil {
		zone = time.Local
	}
	lifetime, stop := context.WithCancel(context.Background())
	return &QueryService{zone: zone, files: copy.queryFiles, now: time.Now, slots: make(chan struct{}, 2), snapshots: map[string]*querySnapshot{}, lifetime: lifetime, stop: stop}
}

var chatPrefix = regexp.MustCompile(`^\[(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})\]\s+\[[^\]]*\](?:\[[^\]]*\])?<([^>]+)>`)

func (s *QueryService) validate(r QueryRequest) (time.Time, time.Time, error) {
	from, err := time.ParseInLocation("2006-01-02", r.FromDate, s.zone)
	if err != nil {
		return from, from, auth.NewHTTPError(400, "请选择有效的开始日期")
	}
	to, err := time.ParseInLocation("2006-01-02", r.ToDate, s.zone)
	today, _ := time.ParseInLocation("2006-01-02", s.now().In(s.zone).Format("2006-01-02"), s.zone)
	if err != nil || to.Before(from) || to.After(today) {
		return from, to, auth.NewHTTPError(400, "结束日期须不早于开始日期，且不能晚于今天")
	}
	if len(r.Player) > 256 || len(r.Keyword) > 1024 {
		return from, to, auth.NewHTTPError(400, "玩家名或关键词过长")
	}
	return from, to, nil
}

func (s *QueryService) Search(ctx context.Context, request QueryRequest) (QueryPage, error) {
	order, err := apitype.ParseSortOrder(request.SortOrder)
	if err != nil {
		return QueryPage{}, auth.NewHTTPError(400, err.Error())
	}
	ctx, cancel := context.WithCancel(ctx)
	stopShutdown := context.AfterFunc(s.lifetime, cancel)
	defer stopShutdown()
	defer cancel()
	if s.lifetime.Err() != nil {
		return QueryPage{}, auth.NewHTTPError(503, "聊天查询服务正在关闭")
	}
	if err := ctx.Err(); err != nil {
		return QueryPage{}, err
	}
	from, to, err := s.validate(request)
	if err != nil {
		return QueryPage{}, err
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return QueryPage{}, ctx.Err()
	default:
		return QueryPage{}, auth.NewHTTPError(429, "聊天查询繁忙，请稍后重试")
	}
	files, err := s.files(ctx, from, to)
	if err != nil {
		return QueryPage{}, err
	}
	defer files.release()
	snapshot, err := scanChatFiles(ctx, files, request, s.zone)
	if err != nil {
		return QueryPage{}, err
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return QueryPage{}, err
	}
	snapshot.id = hex.EncodeToString(token)
	snapshot.created = s.now()
	snapshot.expires = snapshot.created.Add(queryTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return QueryPage{}, auth.NewHTTPError(503, "聊天查询服务正在关闭")
	}
	if err := ctx.Err(); err != nil {
		return QueryPage{}, err
	}
	s.pruneLocked()
	totalBytes := snapshot.bytes
	for _, entry := range s.snapshots {
		totalBytes += entry.bytes
	}
	for len(s.snapshots) >= 8 || totalBytes > maxCacheBytes {
		var oldest *querySnapshot
		for _, entry := range s.snapshots {
			if oldest == nil || entry.created.Before(oldest.created) {
				oldest = entry
			}
		}
		if oldest == nil {
			break
		}
		delete(s.snapshots, oldest.id)
		totalBytes -= oldest.bytes
	}
	s.snapshots[snapshot.id] = snapshot
	return snapshot.page(1, 200, order), nil
}

type TodayMessagesRequest struct {
	Player   string
	Keyword  string
	FromTime string
	ToTime   string
	Page     int
	Limit    int
}

type TodayMessagesResult struct {
	Date         string   `json:"date"`
	FromTime     string   `json:"fromTime,omitempty"`
	ToTime       string   `json:"toTime,omitempty"`
	Page         int      `json:"page"`
	TotalPages   int      `json:"totalPages"`
	TotalMatched int      `json:"totalMatched"`
	Returned     int      `json:"returned"`
	HasMore      bool     `json:"hasMore"`
	Truncated    bool     `json:"truncated"`
	Missing      bool     `json:"missing"`
	Rows         []string `json:"rows"`
}

// TodayMessages returns a budgeted, compact page of today's matching chat lines
// (page=1 is the latest page; each page is ordered chronologically) without polluting pagination cache.
func (s *QueryService) TodayMessages(ctx context.Context, req TodayMessagesRequest) (TodayMessagesResult, error) {
	if len(req.Player) > 256 || len(req.Keyword) > 1024 {
		return TodayMessagesResult{}, auth.NewHTTPError(400, "玩家名或关键词过长")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > todayChatMaxRows {
		limit = todayChatMaxRows
	}
	page := req.Page
	if page <= 0 {
		page = 1
	}

	todayStr := s.now().In(s.zone).Format("2006-01-02")
	today, _ := time.ParseInLocation("2006-01-02", todayStr, s.zone)

	fromClock, hasFrom, err := parseClockBoundary(todayStr, req.FromTime, false, s.zone)
	if err != nil {
		return TodayMessagesResult{}, err
	}
	toClock, hasTo, err := parseClockBoundary(todayStr, req.ToTime, true, s.zone)
	if err != nil {
		return TodayMessagesResult{}, err
	}
	if hasFrom && hasTo && toClock.Before(fromClock) {
		return TodayMessagesResult{}, auth.NewHTTPError(400, "结束时间不能早于开始时间")
	}

	ctx, cancel := context.WithCancel(ctx)
	stopShutdown := context.AfterFunc(s.lifetime, cancel)
	defer stopShutdown()
	defer cancel()
	if s.lifetime.Err() != nil {
		return TodayMessagesResult{}, auth.NewHTTPError(503, "聊天查询服务正在关闭")
	}
	if err := ctx.Err(); err != nil {
		return TodayMessagesResult{}, err
	}

	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return TodayMessagesResult{}, ctx.Err()
	default:
		return TodayMessagesResult{}, auth.NewHTTPError(429, "聊天查询繁忙，请稍后重试")
	}

	files, err := s.files(ctx, today, today)
	if err != nil {
		return TodayMessagesResult{}, err
	}
	defer files.release()

	snapshot, err := scanChatFiles(ctx, files, QueryRequest{Player: req.Player, Keyword: req.Keyword}, s.zone)
	if err != nil {
		return TodayMessagesResult{}, err
	}

	filtered := snapshot.rows
	if hasFrom || hasTo {
		filtered = make([]chatRow, 0, len(snapshot.rows))
		for _, r := range snapshot.rows {
			if hasFrom && r.at.Before(fromClock) {
				continue
			}
			if hasTo && r.at.After(toClock) {
				continue
			}
			filtered = append(filtered, r)
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		if !filtered[i].at.Equal(filtered[j].at) {
			return filtered[i].at.Before(filtered[j].at)
		}
		return filtered[i].order < filtered[j].order
	})

	total := len(filtered)
	totalPages := (total + limit - 1) / limit
	if totalPages == 0 {
		totalPages = 1
	}

	end := total - (page-1)*limit
	if end < 0 {
		end = 0
	}
	start := end - limit
	if start < 0 {
		start = 0
	}

	// Walk backwards from end so byte-budgeted truncation keeps the newest lines in the slice.
	selected := make([]string, 0, end-start)
	usedBytes := 0
	actualStart := end
	for i := end - 1; i >= start; i-- {
		compact := compactChatLine(filtered[i].raw)
		if len(selected) > 0 && usedBytes+len(compact)+1 > todayChatMaxByte {
			break
		}
		usedBytes += len(compact) + 1
		selected = append(selected, compact)
		actualStart = i
	}
	// Reverse back to chronological order.
	for l, r := 0, len(selected)-1; l < r; l, r = l+1, r-1 {
		selected[l], selected[r] = selected[r], selected[l]
	}

	hasMore := actualStart > 0
	return TodayMessagesResult{
		Date:         todayStr,
		FromTime:     strings.TrimSpace(req.FromTime),
		ToTime:       strings.TrimSpace(req.ToTime),
		Page:         page,
		TotalPages:   totalPages,
		TotalMatched: total,
		Returned:     len(selected),
		HasMore:      hasMore,
		Truncated:    hasMore || end < total,
		Missing:      len(snapshot.missing) > 0,
		Rows:         selected,
	}, nil
}

func parseClockBoundary(dayStr, raw string, isEnd bool, zone *time.Location) (time.Time, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false, nil
	}
	if len(trimmed) != 5 || trimmed[2] != ':' {
		return time.Time{}, false, auth.NewHTTPError(400, "时间格式须为 HH:MM，例如 20:00")
	}
	suffix := ":00"
	if isEnd {
		suffix = ":59"
	}
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", dayStr+" "+trimmed+suffix, zone)
	if err != nil {
		return time.Time{}, false, auth.NewHTTPError(400, "时间格式须为 HH:MM，例如 20:00")
	}
	return parsed, true, nil
}

var chatPrefixStrip = regexp.MustCompile(`^\[(\d{4}-\d{2}-\d{2}) (\d{2}:\d{2}:\d{2})\]\s+\[[^\]]*\](?:\[[^\]]*\])?\s*`)

func compactChatLine(raw string) string {
	trimmed := strings.TrimPrefix(raw, "\ufeff")
	loc := chatPrefixStrip.FindStringSubmatchIndex(trimmed)
	if len(loc) >= 6 {
		timePart := trimmed[loc[4]:loc[5]]
		rest := trimmed[loc[1]:]
		return timePart + " " + rest
	}
	return trimmed
}

func scanChatFiles(ctx context.Context, files queryFiles, request QueryRequest, zone *time.Location) (*querySnapshot, error) {
	result := &querySnapshot{missing: files.missing, rows: []chatRow{}, players: []string{}}
	players := map[string]bool{}
	keyword := strings.ToLower(strings.TrimSpace(request.Keyword))
	player := strings.TrimSpace(request.Player)
	var scanned int64
	for _, entry := range files.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := os.Open(entry.path)
		if err != nil {
			return nil, fmt.Errorf("读取聊天文件 %s 失败：%w", entry.name, err)
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			file.Close()
			return nil, fmt.Errorf("聊天文件 %s 不可读取", entry.name)
		}
		scanned += info.Size()
		if scanned > maxQueryBytes {
			file.Close()
			return nil, auth.NewHTTPError(413, "查询文件超过 128 MB，请缩小日期范围")
		}
		err = func() error {
			defer file.Close()
			scanner := bufio.NewScanner(io.LimitReader(file, info.Size()))
			scanner.Buffer(make([]byte, 64*1024), 1024*1024)
			for scanner.Scan() {
				if err := ctx.Err(); err != nil {
					return err
				}
				raw := scanner.Text()
				if raw == "" {
					continue
				}
				matched := chatPrefix.FindStringSubmatch(strings.TrimPrefix(raw, "\ufeff"))
				name := ""
				at := entry.day
				if len(matched) > 0 {
					name = matched[2]
					if value, err := time.ParseInLocation("2006-01-02 15:04:05", matched[1], zone); err == nil {
						at = value
					}
					if len(name) <= 256 && len(players) < 10000 && !players[name] {
						// A substring would retain the entire (possibly filtered-out) line.
						name = strings.Clone(name)
						players[name] = true
						result.players = append(result.players, name)
						result.bytes += len(name)
					}
				}
				if player != "" && !strings.EqualFold(name, player) {
					continue
				}
				if keyword != "" && !strings.Contains(strings.ToLower(raw), keyword) {
					continue
				}
				result.bytes += len(raw) + 64
				if result.bytes > maxResultBytes || len(result.rows) >= maxQueryRows {
					return auth.NewHTTPError(413, "匹配结果过多，请增加玩家或关键词条件")
				}
				result.rows = append(result.rows, chatRow{raw, at, len(result.rows)})
			}
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("读取聊天文件 %s 失败：%w", entry.name, err)
			}
			return nil
		}()
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(result.rows, func(i, j int) bool {
		if result.rows[i].at.Equal(result.rows[j].at) {
			return result.rows[i].order < result.rows[j].order
		}
		return result.rows[i].at.Before(result.rows[j].at)
	})
	sort.Strings(result.players)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *querySnapshot) page(page, size int, order apitype.SortOrder) QueryPage {
	start := min((page-1)*size, len(s.rows))
	end := min(start+size, len(s.rows))
	rows := make([]string, 0, end-start)
	for _, row := range apitype.CopyOrderedRange(s.rows, start, end, order) {
		rows = append(rows, row.raw)
	}
	return QueryPage{SnapshotID: s.id, CreatedAt: s.created, ExpiresAt: s.expires, Total: len(s.rows), Page: page, PageSize: size, SortOrder: order, Rows: rows, Players: s.players, MissingDates: s.missing}
}
func (s *QueryService) Page(id string, page, size int) (QueryPage, error) {
	return s.SortedPage(id, page, size, "asc")
}
func (s *QueryService) SortedPage(id string, page, size int, sortOrder string) (QueryPage, error) {
	order, err := apitype.ParseSortOrder(sortOrder)
	if err != nil {
		return QueryPage{}, auth.NewHTTPError(400, err.Error())
	}
	if page < 1 || page > 100000 || size < 1 || size > 500 {
		return QueryPage{}, auth.NewHTTPError(400, "分页参数无效")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	entry := s.snapshots[id]
	if entry == nil {
		return QueryPage{}, auth.NewHTTPError(410, "查询结果已过期，请重新查询")
	}
	if (page-1)*size >= len(entry.rows) && page != 1 {
		return QueryPage{}, auth.NewHTTPError(400, "页码超出范围")
	}
	return entry.page(page, size, order), nil
}
func (s *QueryService) pruneLocked() {
	for id, entry := range s.snapshots {
		if !s.now().Before(entry.expires) {
			delete(s.snapshots, id)
		}
	}
}
func (s *QueryService) RunCleanup(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer s.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			s.pruneLocked()
			s.mu.Unlock()
		}
	}
}

// Close is idempotent. In-flight scans are cancelled and cannot republish results.
func (s *QueryService) Close() {
	s.mu.Lock()
	s.closed = true
	clear(s.snapshots)
	s.mu.Unlock()
	s.stop()
}
