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
}

func New(reader activityReader, currentKey func(context.Context) (string, error)) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "player", Version: "1.0.0"}, nil)
	addTool(server, reader, "get_my_activity", "返回绑定玩家的破坏和放置汇总，scope=all 查询全部已归档数据和当天。", false)
	addTool(server, reader, "get_my_activity_trend", "按服务器及日期返回绑定玩家的破坏和放置统计，适合画图。", true)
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
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, _ *mcp.CallToolRequest, input activity.Input) (*mcp.CallToolResult, activity.Result, error) {
			player, _ := ctx.Value(subjectKey{}).(string)
			if player == "" {
				return nil, activity.Result{}, errors.New("玩家授权不可用")
			}
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			result, err := reader.Query(ctx, player, input, trend)
			if err != nil && !errors.Is(err, activity.ErrInvalidRange) && !errors.Is(err, activity.ErrUnknownServer) && !errors.Is(err, activity.ErrInvalidScope) {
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
