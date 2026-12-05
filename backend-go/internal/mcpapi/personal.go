package mcpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"player-stats-backend-go/internal/personalcsv"
)

type verificationInput struct {
	Server string `json:"serverId"`
	Code   string `json:"code,omitempty"`
}
type exportInput struct {
	ID string `json:"id"`
}
type verificationResult struct {
	Verified bool `json:"verified"`
}

func registerPersonal(server *mcp.Server, service *personalcsv.Service) {
	addPersonalTool(server, "start_my_verification", "为已绑定账号生成游戏内验证码，仅通过机器人私聊使用。", false,
		func(ctx context.Context, subject personalcsv.Subject, input verificationInput) (personalcsv.Challenge, error) {
			return service.Begin(ctx, subject, input.Server)
		})
	addPersonalTool(server, "confirm_my_verification", "确认游戏内账号验证。", false,
		func(ctx context.Context, subject personalcsv.Subject, input verificationInput) (verificationResult, error) {
			err := service.Confirm(ctx, subject, input.Server, input.Code)
			return verificationResult{Verified: err == nil}, err
		})
	addPersonalTool(server, "search_my_events", "查询已验证账号的操作记录，最多返回 10 条简短预览。", true, service.Search)
	addPersonalTool(server, "start_my_export", "异步导出已验证账号的 CSV，返回任务 ID。", false, service.StartExport)
	addPersonalTool(server, "get_my_export", "查看本人的导出任务状态。", true,
		func(ctx context.Context, subject personalcsv.Subject, input exportInput) (personalcsv.Export, error) {
			return service.Status(ctx, subject, input.ID)
		})
}

func addPersonalTool[In, Out any](server *mcp.Server, name, description string, readOnly bool,
	run func(context.Context, personalcsv.Subject, In) (Out, error),
) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly}},
		func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
			token, _ := ctx.Value(subjectKey{}).(claims)
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			out, err := run(ctx, token.subject(), input)
			return nil, out, publicPersonalError(err)
		})
}

func (c claims) subject() personalcsv.Subject {
	return personalcsv.Subject{Actor: c.Actor, Player: c.PlayerID}
}

func publicPersonalError(err error) error {
	if err == nil {
		return nil
	}
	for _, known := range []error{personalcsv.ErrUnauthorized, personalcsv.ErrRange, personalcsv.ErrServer,
		personalcsv.ErrProof, personalcsv.ErrBusy, personalcsv.ErrMissing} {
		if errors.Is(err, known) {
			return known
		}
	}
	return personalcsv.ErrUnavailable
}

func downloadPersonal(w http.ResponseWriter, r *http.Request, id string, subject personalcsv.Subject, service *personalcsv.Service) {
	if service == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	file, err := service.Download(r.Context(), subject, id)
	if err != nil {
		if errors.Is(err, personalcsv.ErrBusy) {
			http.Error(w, "Export pending", http.StatusConflict)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="my-player-events.csv"`)
	http.ServeContent(w, r, "my-player-events.csv", info.ModTime(), file)
}
