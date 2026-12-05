# 玩家活动 MCP v1

## 连接与授权

Go 后端在 `/mcp/v1` 提供无状态 Streamable HTTP，支持 `initialize`、`notifications/initialized`、`tools/list` 和 `tools/call`。Docker 部署通过管理端口转发此路由，宿主机默认端口为 8843，随 ADMIN_PORT 配置。公开端口 9493 对该路径返回 404。

在 player 管理后台「系统设置 → 分享与插件 → AstrBot 插件」复制现有插件密钥，填入 AstrBot 的 `api_key`。玩家统计接口和 MCP 共用该密钥，后台重置后须在 AstrBot 更新。插件从真实消息读取发送者的游戏 ID 绑定，并检查群白名单。白名单为空时只接受私聊。新增个人逐条日志前需验证游戏账号归属。

每个 MCP 请求以 `Authorization: Bearer <payload>.<signature>` 发送。此凭据用于私有部署的 AstrBot 服务。

- `payload` 是 UTF-8 JSON 的无填充 Base64URL 编码，字段为 `aud`（固定 `player-mcp-v1`）、`sub`（绑定游戏账号）及 `exp`（Unix 秒）。
- `signature` 是对编码后的 `payload` 使用后台插件密钥计算 HMAC-SHA256 的无填充 Base64URL 编码。插件签发 90 秒有效的凭据。服务端接受大于零且最多两分钟的剩余有效期，并检查受众和签名。
- 游戏 ID 由凭据确定。签名和密钥由程序管理，禁止放入模型提示词。传输使用受控内网或 HTTPS。普通群友无需远程沙箱权限。

## 工具

| 工具 | 返回 |
| --- | --- |
| `get_my_activity` | 逐服返回区间内破坏、放置的合计。 |
| `get_my_activity_trend` | 返回相同合计，加上逐服日序列，日期从早到晚。 |

两个工具使用同一套输入，未知字段会被拒绝。仅汇总工具支持全部历史。

| 字段 | 类型 | 语义 |
| --- | --- | --- |
| `scope` | 字符串，可选 | `all` 查全部已归档和可用当天数据，禁止同时指定日期。省略或 `range` 按日期规则查询。 |
| `fromDate` | 字符串，可选 | 服务器本地起始日期，格式 `YYYY-MM-DD`，包含当天。 |
| `toDate` | 字符串，可选 | 服务器本地结束日期，包含当天。仅提供一端时查那天，均省略时查服务器当天。最多 31 个自然日，结束日期不得在未来。 |
| `serverId` | 字符串，可选 | `main`、`sub` 或 `all`。省略等同 `all`。 |

出参使用 MCP 的 `structuredContent`。以下为主服当天趋势示例。

```json
{
  "playerId": "Steve",
  "timezone": "Asia/Shanghai",
  "serverDate": "2026-12-05",
  "fromDate": "2026-12-05",
  "toDate": "2026-12-05",
  "servers": [
    {
      "serverId": "main",
      "counts": {"broken": 14, "placed": 7},
      "coverage": "partial",
      "missingDates": [],
      "latestEventAt": "2026-12-05T21:00:00+08:00",
      "days": [
        {
          "date": "2026-12-05",
          "source": "live",
          "counts": {"broken": 14, "placed": 7},
          "latestEventAt": "2026-12-05T21:00:00+08:00"
        }
      ]
    }
  ]
}
```

- 全部历史响应包含 `scope: all`，每服可附 `archiveFromDate`、`archiveToDate`、`archivedDays` 和档案区间内的 `archiveMissingDays`。这一范围只返回合计和覆盖信息。
- `counts` 为 `null` 表示该范围没有可用数据。计数为零表示可用日志里没有对应动作。单位为匹配的日志事件条数。
- `coverage` 的 `complete` 表示每个请求日均有归档，`partial` 表示有缺失日或包含尚在记录的当天，`unavailable` 表示区间没有可用数据。归档覆盖以导入文件日期为准。
- `source` 为 `imported`、`live` 或 `missing`。当天优先使用 SMB 快照及其缓存聚合，没有可用的 SMB 快照时尝试当天本地只读快照，再使用已有当天导入数据。每服每天只取一个来源。
- `latestEventAt` 仅在可解析的当天快照中提供，表示数据源中最近事件时间。
- 密钥不可用时返回 HTTP `503`，无效或过期凭据返回 HTTP `401`。参数无效和服务暂不可用以 MCP 工具错误返回。
- v1 支持破坏和放置。未来增加指标时使用可选字段，重命名、类型或语义变更通过新的主版本入口发布。调用方应忽略未知输出字段。

## AstrBot 使用方式

开启自然语言个人活动报告，填写 MCP 地址和群白名单，并给人格启用 `get_my_player_activity`。也可以执行 `/活动报告 这周主服按天统计并生成 PDF`。自然语言查询直接调用 MCP。用户要求全部记录，或导出时未限定日期，使用全部历史汇总。按日趋势仍最多查 31 天。HTML/PDF 使用同一份查询结果。

AstrBot 的 MCP 地址填写 player 宿主机的管理入口，例如 `http://player宿主机内网IP:8843/mcp/v1`。

- [MCP Streamable HTTP](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)
- [MCP 工具协议](https://modelcontextprotocol.io/specification/2025-11-25/server/tools)

## 个人明细与异步 CSV

统计仍查询 SQLite。明细查询按服务器和日期读取 CSV，默认包含服务器当天在内的最近 30 天。AstrBot 可通过 personal_csv_days 设置默认值，支持 1 至 90 天。也可指定包含首尾的日期区间，单次最多 90 天。当天只读取一个只读快照来源。

| 工具 | 用途 |
| --- | --- |
| start_my_verification | 生成 15 分钟有效的单次验证码。 |
| confirm_my_verification | 核对游戏服写出的独立证明，按 QQ 用户、游戏 ID 和服务器保存归属。 |
| search_my_events | 返回匹配总数、缺失范围和最多 10 条时间与动作预览。 |
| start_my_export | 后台生成 CSV，立即返回任务 ID。 |
| get_my_export | 返回进度、行数和缺失范围。 |

个人工具的签名凭据需包含 actor，由插件从消息平台与真实发送人计算并签名。现有统计工具仍兼容没有 actor 的凭据。个人工具的参数不接受任意玩家 ID。

下载使用 GET /mcp/v1/exports/{id}，签名凭据与统计入口相同。后端检查任务所属和当前账号归属，不返回可转发的匿名链接。任务完成后保留 30 分钟，重启后需重新提交。CSV 最大 32 MiB，超出时提示缩小日期。插件只在私聊发送附件，完整文件不进入模型上下文。云端外部客户端应保持同等的私聊与身份约束。

游戏服需要安装项目内的 PlayerLogger 验证命令。验证目录是 CSV 所在目录下的 account-verification，Go 后端可通过同一 SMB 连接访问。仅使用第三方原生日志器的部署也需要另外提供兼容的游戏端验证命令，普通日志和聊天记录无法完成验证。
