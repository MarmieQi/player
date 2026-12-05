package mcpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"player-stats-backend-go/internal/activity"
)

const Path = "/mcp/v1"

type subjectKey struct{}

type claims struct {
	Audience  string `json:"aud"`
	PlayerID  string `json:"sub"`
	ExpiresAt int64  `json:"exp"`
}

type activityReader interface {
	Query(context.Context, string, activity.Input, bool) (activity.Result, error)
	Resources(context.Context, string, activity.ResourceInput) (activity.ResourceResult, error)
	Milestones(context.Context, string, activity.MilestoneInput) (activity.MilestoneResult, error)
	Details(context.Context, string, activity.DetailsInput) (activity.DetailsResult, error)
	TodayGroupChat(context.Context, activity.TodayGroupChatInput) (activity.TodayGroupChatResult, error)
}

func New(reader activityReader, currentKey func(context.Context) (string, error)) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "player", Version: "1.0.0"}, nil)
	addTool(server, reader, "get_my_activity", "返回绑定玩家的破坏和放置汇总，scope=all 查询全部已归档数据和当天。", false)
	addTool(server, reader, "get_my_activity_trend", "按服务器及日期返回绑定玩家的破坏和放置统计，适合画图。", true)
	addTypedTool(server, "get_my_resources", "返回绑定玩家的矿物、原木、树苗采集明细（含当天实时数据，支持按 keyword 过滤，如 钻石），适合快速查询挖矿数量。",
		func(ctx context.Context, player string, input activity.ResourceInput) (activity.ResourceResult, error) {
			return reader.Resources(ctx, player, input)
		})
	addTypedTool(server, "get_my_milestones", "返回绑定玩家的首次上线时间与历史里程碑记录。",
		func(ctx context.Context, player string, input activity.MilestoneInput) (activity.MilestoneResult, error) {
			return reader.Milestones(ctx, player, input)
		})
	addTypedTool(server, "get_my_activity_details", "返回绑定玩家在单个服务器最多连续 7 天的脱敏行为明细（维度分布、24小时活跃、Top方块及最近事件，不含坐标与/w私信），支持按 block 方块名/ID 智能过滤。",
		func(ctx context.Context, player string, input activity.DetailsInput) (activity.DetailsResult, error) {
			return reader.Details(ctx, player, input)
		})
	addTypedTool(server, "get_today_group_chat", "返回当天的群服公屏聊天记录（紧凑格式，支持 fromTime/toTime 时段切片与 page 向前翻页，单页最多 200 条/24KB），可按玩家或关键词筛选。",
		func(ctx context.Context, _ string, input activity.TodayGroupChatInput) (activity.TodayGroupChatResult, error) {
			return reader.TodayGroupChat(ctx, input)
		})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret, err := currentKey(r.Context())
		if err != nil || len(strings.TrimSpace(secret)) < 32 {
			http.Error(w, "Plugin key unavailable", http.StatusServiceUnavailable)
			return
		}
		player := verify(r.Header.Get("Authorization"), []byte(strings.TrimSpace(secret)), time.Now())
		if player == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), subjectKey{}, player)))
	})
}

func addTool(server *mcp.Server, reader activityReader, name, description string, trend bool) {
	addTypedTool(server, name, description,
		func(ctx context.Context, player string, input activity.Input) (activity.Result, error) {
			return reader.Query(ctx, player, input, trend)
		})
}

func addTypedTool[In any, Out any](server *mcp.Server, name, description string, fn func(context.Context, string, In) (Out, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
			var zero Out
			player, _ := ctx.Value(subjectKey{}).(string)
			if player == "" {
				return nil, zero, errors.New("玩家授权不可用")
			}
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			result, err := fn(ctx, player, input)
			if err != nil &&
				!errors.Is(err, activity.ErrInvalidRange) &&
				!errors.Is(err, activity.ErrUnknownServer) &&
				!errors.Is(err, activity.ErrInvalidScope) &&
				!errors.Is(err, activity.ErrUnknownCategory) &&
				!errors.Is(err, activity.ErrRequireSingleServer) &&
				!errors.Is(err, activity.ErrDetailRangeTooWide) &&
				!errors.Is(err, activity.ErrGroupChatUnavailable) &&
				!errors.Is(err, activity.ErrInvalidChatLimit) &&
				!errors.Is(err, activity.ErrInvalidChatTimeRange) {
				err = errors.New("活动统计暂时不可用，请稍后重试")
			}
			return nil, result, err
		})
}

func verify(header string, secret []byte, now time.Time) string {
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || len(raw) > 1024 {
		return ""
	}
	payload, signature, ok := strings.Cut(raw, ".")
	if !ok {
		return ""
	}
	digest, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	if !hmac.Equal(mac.Sum(nil), digest) {
		return ""
	}
	decoded, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ""
	}
	var token claims
	if json.Unmarshal(decoded, &token) != nil || token.Audience != "player-mcp-v1" ||
		token.ExpiresAt <= now.Unix() || token.ExpiresAt > now.Add(2*time.Minute).Unix() {
		return ""
	}
	if len(token.PlayerID) > 128 || strings.TrimSpace(token.PlayerID) != token.PlayerID {
		return ""
	}
	return token.PlayerID
}
