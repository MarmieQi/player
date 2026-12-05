package activity

import (
	"context"
	"errors"
	"time"

	"player-stats-backend-go/internal/importer"
	"player-stats-backend-go/internal/stats"
	"player-stats-backend-go/internal/storage"
)

const DateLayout = "2006-01-02"

var ErrInvalidRange = errors.New("日期须为 YYYY-MM-DD，覆盖 1 至 31 天且不能查询未来")
var ErrUnknownServer = errors.New("serverId 须为 main、sub 或 all")

type Input struct {
	FromDate string `json:"fromDate,omitempty" jsonschema:"服务器时区起始日期 YYYY-MM-DD，省略时使用另一端或今天"`
	ToDate   string `json:"toDate,omitempty" jsonschema:"服务器时区结束日期 YYYY-MM-DD，包含当天"`
	ServerID string `json:"serverId,omitempty" jsonschema:"main、sub 或 all，省略时查询两个服"`
}

type Result struct {
	PlayerID   string         `json:"playerId"`
	Timezone   string         `json:"timezone"`
	ServerDate string         `json:"serverDate"`
	FromDate   string         `json:"fromDate"`
	ToDate     string         `json:"toDate"`
	Servers    []ServerResult `json:"servers"`
}

type ServerResult struct {
	ServerID      string              `json:"serverId"`
	Counts        *stats.Counts       `json:"counts"`
	Coverage      string              `json:"coverage"`
	MissingDates  []string            `json:"missingDates"`
	LatestEventAt *time.Time          `json:"latestEventAt,omitempty"`
	Days          []stats.ActivityDay `json:"days,omitempty"`
}

type Service struct {
	archive  *stats.Service
	live     *importer.Service
	location *time.Location
}

func New(archive *stats.Service, live *importer.Service, location *time.Location) *Service {
	return &Service{archive: archive, live: live, location: location}
}

func (s *Service) Query(ctx context.Context, player string, input Input, trend bool) (Result, error) {
	today := storage.Date(time.Now().In(s.location))
	from, to, err := dates(input, today, s.location)
	if err != nil {
		return Result{}, err
	}
	servers := []string{"main", "sub"}
	switch input.ServerID {
	case "", "all":
	case "main", "sub":
		servers = []string{input.ServerID}
	default:
		return Result{}, ErrUnknownServer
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
