package mcpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"player-stats-backend-go/internal/activity"
	"player-stats-backend-go/internal/importer"
)

type activityStub struct {
	calls          int
	resourceCalls  int
	milestoneCalls int
	detailCalls    int
	chatCalls      int
}

func (s *activityStub) Query(_ context.Context, player string, input activity.Input, trend bool) (activity.Result, error) {
	s.calls++
	if !trend || input.ServerID != "main" {
		return activity.Result{}, activity.ErrUnknownServer
	}
	return activity.Result{PlayerID: player, Timezone: "Asia/Shanghai", Servers: []activity.ServerResult{}}, nil
}

func (s *activityStub) Resources(_ context.Context, player string, input activity.ResourceInput) (activity.ResourceResult, error) {
	s.resourceCalls++
	if input.Category == "invalid" {
		return activity.ResourceResult{}, activity.ErrUnknownCategory
	}
	return activity.ResourceResult{Scope: "all", PlayerID: player, Timezone: "Asia/Shanghai", Servers: []activity.ServerResourceResult{}}, nil
}

func (s *activityStub) Milestones(_ context.Context, player string, _ activity.MilestoneInput) (activity.MilestoneResult, error) {
	s.milestoneCalls++
	return activity.MilestoneResult{PlayerID: player, Timezone: "Asia/Shanghai", Servers: []activity.ServerMilestoneResult{}}, nil
}

func (s *activityStub) Details(_ context.Context, player string, input activity.DetailsInput) (activity.DetailsResult, error) {
	s.detailCalls++
	if input.ServerID != "main" && input.ServerID != "sub" {
		return activity.DetailsResult{}, activity.ErrRequireSingleServer
	}
	return activity.DetailsResult{
		ServerID:       input.ServerID,
		PlayerID:       player,
		Timezone:       "Asia/Shanghai",
		CoveredDates:   []string{},
		MissingDates:   []string{},
		ActionCounts:   map[string]int64{},
		Dimensions:     map[string]int64{},
		HourlyActivity: []importer.HourCountItem{},
		RecentEvents:   []importer.DesensitizedEvent{},
	}, nil
}

func (s *activityStub) TodayGroupChat(_ context.Context, input activity.TodayGroupChatInput) (activity.TodayGroupChatResult, error) {
	s.chatCalls++
	if input.Limit > 200 {
		return activity.TodayGroupChatResult{}, activity.ErrInvalidChatLimit
	}
	return activity.TodayGroupChatResult{
		Timezone:   "Asia/Shanghai",
		Date:       "2026-12-05",
		Page:       1,
		TotalPages: 1,
		Rows:       []string{"20:00:00 <Steve> hi"},
	}, nil
}

func TestMCPToolUsesSignedSubject(t *testing.T) {
	secret := strings.Repeat("a", 32)
	stub := new(activityStub)
	current := secret
	handler := New(stub, func(context.Context) (string, error) { return current, nil })
	expired := testToken(secret, "Steve", time.Now().Add(-time.Minute))
	valid := testToken(secret, "Steve", time.Now().Add(time.Minute))
	args := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_my_activity_trend","arguments":{"serverId":"main"}}}`
	for _, token := range []string{"", expired, testToken(secret+"b", "Steve", time.Now().Add(time.Minute))} {
		if res := callMCP(handler, token, args); res.Code != http.StatusUnauthorized {
			t.Fatalf("invalid token gave %d: %s", res.Code, res.Body)
		}
	}
	res := callMCP(handler, valid, args)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"playerId":"Steve"`) || stub.calls != 1 {
		t.Fatalf("scoped call returned %d with %d calls: %s", res.Code, stub.calls, res.Body)
	}
	injected := strings.Replace(args, `"serverId":"main"`, `"serverId":"main","playerId":"Other"`, 1)
	res = callMCP(handler, valid, injected)
	if stub.calls != 1 || strings.Contains(res.Body.String(), `"playerId":"Other"`) {
		t.Fatalf("unexpected subject override: %s", res.Body)
	}
	current = strings.Repeat("b", 32)
	if res := callMCP(handler, valid, args); res.Code != http.StatusUnauthorized {
		t.Fatalf("old signature after rotation gave %d: %s", res.Code, res.Body)
	}
	replacement := testToken(current, "Steve", time.Now().Add(time.Minute))
	if res := callMCP(handler, replacement, args); res.Code != http.StatusOK || stub.calls != 2 {
		t.Fatalf("new signature after rotation gave %d with %d calls: %s", res.Code, stub.calls, res.Body)
	}
	resArgs := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_my_resources","arguments":{"category":"ore"}}}`
	if res := callMCP(handler, replacement, resArgs); res.Code != http.StatusOK || stub.resourceCalls != 1 || !strings.Contains(res.Body.String(), `"playerId":"Steve"`) {
		t.Fatalf("get_my_resources failed: %d %s", res.Code, res.Body)
	}
	mileArgs := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_my_milestones","arguments":{"serverId":"main"}}}`
	if res := callMCP(handler, replacement, mileArgs); res.Code != http.StatusOK || stub.milestoneCalls != 1 || !strings.Contains(res.Body.String(), `"playerId":"Steve"`) {
		t.Fatalf("get_my_milestones failed: %d %s", res.Code, res.Body)
	}
	detArgs := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_my_activity_details","arguments":{"serverId":"main","block":"钻石矿"}}}`
	if res := callMCP(handler, replacement, detArgs); res.Code != http.StatusOK || stub.detailCalls != 1 || !strings.Contains(res.Body.String(), `"playerId":"Steve"`) {
		t.Fatalf("get_my_activity_details failed: %d %s", res.Code, res.Body)
	}
	chatArgs := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_today_group_chat","arguments":{"player":"Steve","limit":10}}}`
	if res := callMCP(handler, replacement, chatArgs); res.Code != http.StatusOK || stub.chatCalls != 1 || !strings.Contains(res.Body.String(), `Steve`) {
		t.Fatalf("get_today_group_chat failed: %d %s", res.Code, res.Body)
	}
}

func callMCP(handler http.Handler, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func testToken(secret, player string, expiry time.Time) string {
	raw, _ := json.Marshal(claims{"player-mcp-v1", player, expiry.Unix()})
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
