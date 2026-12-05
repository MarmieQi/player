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
)

type activityStub struct{ calls int }

func (s *activityStub) Query(_ context.Context, player string, input activity.Input, trend bool) (activity.Result, error) {
	s.calls++
	if !trend || input.ServerID != "main" {
		return activity.Result{}, activity.ErrUnknownServer
	}
	return activity.Result{PlayerID: player, Timezone: "Asia/Shanghai", Servers: []activity.ServerResult{}}, nil
}

func TestMCPToolUsesSignedSubject(t *testing.T) {
	secret := strings.Repeat("a", 32)
	stub := new(activityStub)
	current := secret
	handler := New(stub, func(context.Context) (string, error) { return current, nil }, nil)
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
	raw, _ := json.Marshal(claims{Audience: "player-mcp-v1", PlayerID: player, ExpiresAt: expiry.Unix()})
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
