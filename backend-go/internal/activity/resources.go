package activity

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"player-stats-backend-go/internal/catalog"
	"player-stats-backend-go/internal/storage"
)

var ErrUnknownCategory = errors.New("category 须为 ore、wood、sapling 或 all")

type ResourceInput struct {
	Scope    string `json:"scope,omitempty" jsonschema:"all 为全部已归档历史及当天，range 为按日期区间查询"`
	FromDate string `json:"fromDate,omitempty" jsonschema:"服务器时区起始日期 YYYY-MM-DD"`
	ToDate   string `json:"toDate,omitempty" jsonschema:"服务器时区结束日期 YYYY-MM-DD，包含当天"`
	ServerID string `json:"serverId,omitempty" jsonschema:"main、sub 或 all，省略时查询两个服"`
	Category string `json:"category,omitempty" jsonschema:"ore（矿物）、wood（原木）、sapling（树苗）或 all，默认 all"`
	Keyword  string `json:"keyword,omitempty" jsonschema:"可选，按中文名或类型关键字过滤（如 钻石、橡木）"`
}

type ResourceItem struct {
	Category string `json:"category"`
	Type     string `json:"type"`
	Label    string `json:"label"`
	Count    int64  `json:"count"`
}

type ServerResourceResult struct {
	ServerID     string           `json:"serverId"`
	IncludesLive bool             `json:"includesLive,omitempty"`
	Totals       map[string]int64 `json:"totals"`
	Items        []ResourceItem   `json:"items"`
}

type ResourceResult struct {
	Scope      string                 `json:"scope"`
	PlayerID   string                 `json:"playerId"`
	Timezone   string                 `json:"timezone"`
	ServerDate string                 `json:"serverDate"`
	FromDate   string                 `json:"fromDate,omitempty"`
	ToDate     string                 `json:"toDate,omitempty"`
	Servers    []ServerResourceResult `json:"servers"`
}

type MilestoneInput struct {
	ServerID string `json:"serverId,omitempty" jsonschema:"main、sub 或 all，省略时查询两个服"`
}

type MilestoneItem struct {
	Type       string `json:"type"`
	Label      string `json:"label"`
	Achieved   bool   `json:"achieved"`
	AchievedAt string `json:"achievedAt,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

type ServerMilestoneResult struct {
	ServerID    string          `json:"serverId"`
	FirstSeenAt string          `json:"firstSeenAt,omitempty"`
	Milestones  []MilestoneItem `json:"milestones"`
}

type MilestoneResult struct {
	PlayerID   string                  `json:"playerId"`
	Timezone   string                  `json:"timezone"`
	ServerDate string                  `json:"serverDate"`
	Servers    []ServerMilestoneResult `json:"servers"`
}

func resolveServers(serverID string) ([]string, error) {
	switch serverID {
	case "", "all":
		return []string{"main", "sub"}, nil
	case "main", "sub":
		return []string{serverID}, nil
	default:
		return nil, ErrUnknownServer
	}
}

func resourceLabel(category, typ string) string {
	switch category {
	case "ore":
		return catalog.OreLabel(typ)
	case "wood":
		return catalog.WoodLabel(typ)
	case "sapling":
		return catalog.SaplingLabel(typ)
	default:
		return typ
	}
}

func (s *Service) Resources(ctx context.Context, player string, input ResourceInput) (ResourceResult, error) {
	today := storage.Date(time.Now().In(s.location))
	servers, err := resolveServers(input.ServerID)
	if err != nil {
		return ResourceResult{}, err
	}
	category := input.Category
	if category == "" {
		category = "all"
	}
	switch category {
	case "all", "ore", "wood", "sapling":
	default:
		return ResourceResult{}, ErrUnknownCategory
	}

	scope := input.Scope
	if scope == "" {
		if input.FromDate != "" || input.ToDate != "" {
			scope = "range"
		} else {
			scope = "all"
		}
	}
	var fromDate, toDate string
	switch scope {
	case "all":
		if input.FromDate != "" || input.ToDate != "" {
			return ResourceResult{}, ErrInvalidScope
		}
	case "range":
		from, to, err := dates(Input{FromDate: input.FromDate, ToDate: input.ToDate}, today, s.location)
		if err != nil {
			return ResourceResult{}, err
		}
		fromDate, toDate = storage.Date(from), storage.Date(to)
	default:
		return ResourceResult{}, ErrInvalidScope
	}

	result := ResourceResult{
		Scope:      scope,
		PlayerID:   player,
		Timezone:   s.location.String(),
		ServerDate: today,
		FromDate:   fromDate,
		ToDate:     toDate,
		Servers:    make([]ServerResourceResult, 0, len(servers)),
	}
	includeToday := scope == "all" || (fromDate <= today && toDate >= today)
	keyword := strings.ToLower(strings.TrimSpace(input.Keyword))

	for _, server := range servers {
		rows, err := s.archive.ArchivedResources(ctx, server, player, fromDate, toDate, category)
		if err != nil {
			return ResourceResult{}, err
		}
		type resKey struct{ category, typ string }
		merged := make(map[resKey]int64, len(rows))
		for _, row := range rows {
			merged[resKey{row.Category, row.Type}] += row.Count
		}
		var includesLive bool
		if includeToday && s.live != nil {
			liveRows, found, _ := s.live.TodayResources(ctx, server, player, today)
			if ctx.Err() != nil {
				return ResourceResult{}, ctx.Err()
			}
			if found {
				includesLive = true
				for _, lr := range liveRows {
					if category != "all" && lr.Category != category {
						continue
					}
					merged[resKey{lr.Category, lr.Type}] += lr.Count
				}
			}
		}

		totals := map[string]int64{}
		items := make([]ResourceItem, 0, len(merged))
		for k, count := range merged {
			if count <= 0 {
				continue
			}
			label := resourceLabel(k.category, k.typ)
			if keyword != "" &&
				!strings.Contains(strings.ToLower(label), keyword) &&
				!strings.Contains(strings.ToLower(k.typ), keyword) {
				continue
			}
			totals[k.category] += count
			items = append(items, ResourceItem{
				Category: k.category,
				Type:     k.typ,
				Label:    label,
				Count:    count,
			})
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].Count != items[j].Count {
				return items[i].Count > items[j].Count
			}
			if items[i].Category != items[j].Category {
				return items[i].Category < items[j].Category
			}
			return items[i].Type < items[j].Type
		})
		result.Servers = append(result.Servers, ServerResourceResult{
			ServerID:     server,
			IncludesLive: includesLive,
			Totals:       totals,
			Items:        items,
		})
	}
	return result, nil
}

func (s *Service) Milestones(ctx context.Context, player string, input MilestoneInput) (MilestoneResult, error) {
	today := storage.Date(time.Now().In(s.location))
	servers, err := resolveServers(input.ServerID)
	if err != nil {
		return MilestoneResult{}, err
	}

	result := MilestoneResult{
		PlayerID:   player,
		Timezone:   s.location.String(),
		ServerDate: today,
		Servers:    make([]ServerMilestoneResult, 0, len(servers)),
	}
	for _, server := range servers {
		firstSeen, records, err := s.archive.PlayerMilestones(ctx, server, player)
		if err != nil {
			return MilestoneResult{}, err
		}
		serverRes := ServerMilestoneResult{
			ServerID:   server,
			Milestones: make([]MilestoneItem, 0, len(catalog.MilestoneTypes)),
		}
		if firstSeen != nil {
			serverRes.FirstSeenAt = firstSeen.In(s.location).Format("2006-01-02 15:04:05")
		}
		for _, typ := range catalog.MilestoneTypes {
			item := MilestoneItem{
				Type:  typ.Type,
				Label: typ.Label,
			}
			if rec, ok := records[typ.Type]; ok {
				item.Achieved = true
				item.AchievedAt = rec.FirstSeenAt.In(s.location).Format("2006-01-02 15:04:05")
				item.Detail = rec.Detail
			}
			serverRes.Milestones = append(serverRes.Milestones, item)
		}
		result.Servers = append(result.Servers, serverRes)
	}
	return result, nil
}
