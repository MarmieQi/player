package activity

import (
	"context"
	"errors"
	"strings"
	"time"

	"player-stats-backend-go/internal/auth"
	"player-stats-backend-go/internal/groupchat"
	"player-stats-backend-go/internal/importer"
	"player-stats-backend-go/internal/stats"
	"player-stats-backend-go/internal/storage"
)

const DateLayout = "2006-01-02"

var ErrInvalidRange = errors.New("日期须为 YYYY-MM-DD，覆盖 1 至 31 天且不能查询未来")
var ErrInvalidScope = errors.New("全部历史只支持汇总且不能同时指定日期，分日统计最多查询 31 天")
var ErrUnknownServer = errors.New("serverId 须为 main、sub 或 all")
var ErrGroupChatUnavailable = errors.New("群服聊天查询尚未配置")
var ErrInvalidChatLimit = errors.New("limit 须在 1 至 200 之间，page 须大于等于 1")
var ErrInvalidChatTimeRange = errors.New("时间格式须为 HH:MM，且结束时间不能早于开始时间")

type Input struct {
	Scope    string `json:"scope,omitempty" jsonschema:"all 为全部历史汇总，range 为按日期查询"`
	FromDate string `json:"fromDate,omitempty" jsonschema:"服务器时区起始日期 YYYY-MM-DD，省略时使用另一端或今天"`
	ToDate   string `json:"toDate,omitempty" jsonschema:"服务器时区结束日期 YYYY-MM-DD，包含当天"`
	ServerID string `json:"serverId,omitempty" jsonschema:"main、sub 或 all，省略时查询两个服"`
}

type Result struct {
	Scope      string         `json:"scope,omitempty"`
	PlayerID   string         `json:"playerId"`
	Timezone   string         `json:"timezone"`
	ServerDate string         `json:"serverDate"`
	FromDate   string         `json:"fromDate"`
	ToDate     string         `json:"toDate"`
	Servers    []ServerResult `json:"servers"`
}

type ServerResult struct {
	ArchiveFromDate    string              `json:"archiveFromDate,omitempty"`
	ArchiveToDate      string              `json:"archiveToDate,omitempty"`
	ArchivedDays       int                 `json:"archivedDays,omitempty"`
	ArchiveMissingDays int                 `json:"archiveMissingDays,omitempty"`
	ServerID           string              `json:"serverId"`
	Counts             *stats.Counts       `json:"counts"`
	Coverage           string              `json:"coverage"`
	MissingDates       []string            `json:"missingDates"`
	LatestEventAt      *time.Time          `json:"latestEventAt,omitempty"`
	Days               []stats.ActivityDay `json:"days,omitempty"`
}

type GroupChatReader interface {
	TodayMessages(ctx context.Context, req groupchat.TodayMessagesRequest) (groupchat.TodayMessagesResult, error)
}

type Service struct {
	archive   *stats.Service
	live      *importer.Service
	groupChat GroupChatReader
	location  *time.Location
}

func New(archive *stats.Service, live *importer.Service, location *time.Location) *Service {
	return &Service{archive: archive, live: live, location: location}
}

func (s *Service) WithGroupChat(reader GroupChatReader) *Service {
	s.groupChat = reader
	return s
}

type TodayGroupChatInput struct {
	Player   string `json:"player,omitempty" jsonschema:"可选，按游戏 ID 筛选发言（不区分大小写）"`
	Keyword  string `json:"keyword,omitempty" jsonschema:"可选，按关键词筛选聊天内容"`
	FromTime string `json:"fromTime,omitempty" jsonschema:"可选，当天起始时间 HH:MM（如 19:00）"`
	ToTime   string `json:"toTime,omitempty" jsonschema:"可选，当天结束时间 HH:MM（如 22:30）"`
	Page     int    `json:"page,omitempty" jsonschema:"页码，从 1 开始（1 为最新一页，2 往前翻），默认 1"`
	Limit    int    `json:"limit,omitempty" jsonschema:"每页最多返回条数，1 至 200，默认 100（受 24KB 安全字节预算保护）"`
}

type TodayGroupChatResult struct {
	Timezone     string   `json:"timezone"`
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

func (s *Service) TodayGroupChat(ctx context.Context, input TodayGroupChatInput) (TodayGroupChatResult, error) {
	if s.groupChat == nil {
		return TodayGroupChatResult{}, ErrGroupChatUnavailable
	}
	if input.Limit < 0 || input.Limit > 200 || input.Page < 0 {
		return TodayGroupChatResult{}, ErrInvalidChatLimit
	}
	res, err := s.groupChat.TodayMessages(ctx, groupchat.TodayMessagesRequest{
		Player:   strings.TrimSpace(input.Player),
		Keyword:  strings.TrimSpace(input.Keyword),
		FromTime: strings.TrimSpace(input.FromTime),
		ToTime:   strings.TrimSpace(input.ToTime),
		Page:     input.Page,
		Limit:    input.Limit,
	})
	if err != nil {
		var httpErr *auth.HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == 400 {
			return TodayGroupChatResult{}, ErrInvalidChatTimeRange
		}
		return TodayGroupChatResult{}, err
	}
	rows := res.Rows
	if rows == nil {
		rows = []string{}
	}
	return TodayGroupChatResult{
		Timezone:     s.location.String(),
		Date:         res.Date,
		FromTime:     res.FromTime,
		ToTime:       res.ToTime,
		Page:         res.Page,
		TotalPages:   res.TotalPages,
		TotalMatched: res.TotalMatched,
		Returned:     res.Returned,
		HasMore:      res.HasMore,
		Truncated:    res.Truncated,
		Missing:      res.Missing,
		Rows:         rows,
	}, nil
}

func (s *Service) Query(ctx context.Context, player string, input Input, trend bool) (Result, error) {
	today := storage.Date(time.Now().In(s.location))

	servers, err := resolveServers(input.ServerID)
	if err != nil {
		return Result{}, err
	}
	if input.Scope == "all" {
		if trend || input.FromDate != "" || input.ToDate != "" {
			return Result{}, ErrInvalidScope
		}
		return s.history(ctx, player, servers, today)
	}
	if input.Scope != "" && input.Scope != "range" {
		return Result{}, ErrInvalidScope
	}
	from, to, err := dates(input, today, s.location)
	if err != nil {
		return Result{}, err
	}
	result := Result{PlayerID: player, Timezone: s.location.String(), ServerDate: today, FromDate: storage.Date(from), ToDate: storage.Date(to)}
	for _, server := range servers {
		series, err := s.server(ctx, server, player, from, to, today, trend)
		if err != nil {
			return Result{}, err
		}
		result.Servers = append(result.Servers, series)
	}
	return result, nil
}

func (s *Service) history(ctx context.Context, player string, servers []string, today string) (Result, error) {
	date, _ := time.ParseInLocation(DateLayout, today, s.location)
	result := Result{Scope: "all", PlayerID: player, Timezone: s.location.String(), ServerDate: today,
		FromDate: today, ToDate: today}
	for _, server := range servers {
		archive, err := s.archive.ActivityHistory(ctx, server, player, today)
		if err != nil {
			return Result{}, err
		}
		current, err := s.server(ctx, server, player, date, date, today, false)
		if err != nil {
			return Result{}, err
		}
		if archive.Counts != nil {
			current.ArchiveFromDate = archive.FirstDate
			current.ArchiveToDate = archive.LastDate
			current.ArchivedDays = archive.CoveredDays
			current.ArchiveMissingDays = archive.MissingDays
			if archive.FirstDate < result.FromDate {
				result.FromDate = archive.FirstDate
			}
			if current.Counts == nil {
				current.Counts = archive.Counts
			} else {
				current.Counts.Broken += archive.Counts.Broken
				current.Counts.Placed += archive.Counts.Placed
			}
			current.Coverage = "partial"
		}
		result.Servers = append(result.Servers, current)
	}
	return result, nil
}

func dates(input Input, today string, loc *time.Location) (time.Time, time.Time, error) {
	if input.FromDate == "" {
		input.FromDate = input.ToDate
	}
	if input.FromDate == "" {
		input.FromDate = today
	}
	if input.ToDate == "" {
		input.ToDate = input.FromDate
	}
	from, errFrom := time.ParseInLocation(DateLayout, input.FromDate, loc)
	to, errTo := time.ParseInLocation(DateLayout, input.ToDate, loc)
	if errFrom != nil || errTo != nil || storage.Date(from) != input.FromDate || storage.Date(to) != input.ToDate || to.Before(from) || to.After(from.AddDate(0, 0, 30)) || input.ToDate > today {
		return time.Time{}, time.Time{}, ErrInvalidRange
	}
	return from, to, nil
}

func (s *Service) server(ctx context.Context, server, player string, from, to time.Time, today string, trend bool) (ServerResult, error) {
	archived, err := s.archive.ArchivedActivity(ctx, server, player, from, to)
	if err != nil {
		return ServerResult{}, err
	}
	result := ServerResult{ServerID: server, Coverage: "complete", MissingDates: []string{}}
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		date := storage.Date(day)
		item := stats.ActivityDay{Date: date, Source: "missing"}
		if counts, ok := archived[date]; ok {
			item.Source, item.Counts = "imported", &counts
		}
		if date == today {
			live, found, _ := s.live.TodayActivity(ctx, server, player, today)
			if ctx.Err() != nil {
				return ServerResult{}, ctx.Err()
			}
			if found {
				item.Source = "live"
				item.Counts = &stats.Counts{Broken: live.Broken, Placed: live.Placed}
				if !live.Latest.IsZero() {
					item.LatestEventAt = &live.Latest
					result.LatestEventAt = &live.Latest
				}
			}
			result.Coverage = "partial"
		}
		if item.Counts == nil {
			result.MissingDates = append(result.MissingDates, date)
			result.Coverage = "partial"
		} else {
			if result.Counts == nil {
				result.Counts = &stats.Counts{}
			}
			result.Counts.Broken += item.Counts.Broken
			result.Counts.Placed += item.Counts.Placed
		}
		if trend {
			result.Days = append(result.Days, item)
		}
	}
	if result.Counts == nil {
		result.Coverage = "unavailable"
	}
	return result, nil
}
