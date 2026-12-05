"""Compose a scoped Agent run with MCP queries and a local renderer."""

import asyncio
import json
from pathlib import Path

from .activity_client import ActivityError
from .activity_reports import render_report


def compact_activity(data):
    """Give the model summary counts and compact daily rows."""
    result = {key: data[key] for key in ("scope", "fromDate", "toDate", "serverDate") if key in data}
    result["servers"] = []
    for server in data["servers"]:
        item = {key: server[key] for key in ("serverName", "counts", "coverage", "missingDates", "latestEventAt",
                                                       "archiveFromDate", "archiveToDate", "archivedDays", "archiveMissingDays")
                if server.get(key) or key == "counts"}
        if "days" in server:
            result["dayFields"] = ("date", "broken", "placed")
            item["days"] = [
                (day["date"], (day["counts"] or {}).get("broken"), (day["counts"] or {}).get("placed"))
                for day in server["days"]
            ]
        result["servers"].append(item)
    return result


def activity_json(data):
    return json.dumps(data, ensure_ascii=False, separators=(",", ":"))


def activity_arguments(from_date, to_date, server_id, scope):
    if scope not in ("", "range", "all"):
        raise ActivityError("范围请选择当天、日期区间或全部历史。")
    if scope == "all" and (from_date or to_date):
        raise ActivityError("全部历史查询无需指定日期。")
    arguments = {"fromDate": from_date, "toDate": to_date, "serverId": server_id}
    if scope == "all":
        arguments["scope"] = scope
    return arguments


async def run_activity_agent(context, event, client, player_id, prompt, directory):
    from pydantic import Field
    from pydantic.dataclasses import dataclass

    try:
        from astrbot.api import FunctionTool, ToolSet
    except ImportError:
        from astrbot.core.agent.tool import FunctionTool, ToolSet

    datasets = {}
    queries = {}
    attachment = None

    @dataclass
    class QueryActivity(FunctionTool):
        name: str = "query_player_mcp"
        description: str = "查询当前绑定玩家的破坏和放置统计。选择日期、服务器以及是否按天返回。"
        parameters: dict = Field(default_factory=lambda: {
            "type": "object",
            "properties": {
                "from_date": {"type": "string", "description": "起始日期 YYYY-MM-DD"},
                "to_date": {"type": "string", "description": "结束日期 YYYY-MM-DD"},
                "server_id": {"type": "string", "enum": ["main", "sub", "all"],
                              "description": "main 为主服，sub 为生电服，all 为两服"},
                "trend": {"type": "boolean", "description": "仅 31 天内分日查询时设为 true"},
                "scope": {"type": "string", "enum": ["range", "all"],
                          "description": "all 为全历史汇总，不能同时传日期或分日。"},
            },
            "additionalProperties": False,
        })

        async def call(self, context, from_date="", to_date="", server_id="all", trend=False, scope="range"):
            try:
                args = activity_arguments(from_date, to_date, server_id, scope)
                key = (tuple(args.items()), trend)
                if key in queries:
                    return f"该查询已完成，使用数据编号 {queries[key]}。"
                data = await client.query(player_id, args, trend=trend)
            except ActivityError as exc:
                return str(exc)
            reference = str(len(datasets) + 1)
            datasets[reference] = data
            queries[key] = reference
            return activity_json({"dataset": reference, "data": compact_activity(data)})

    @dataclass
    class RenderActivity(FunctionTool):
        name: str = "render_player_activity"
        description: str = "将当前运行的查询结果生成文件。dataset 使用查询返回的编号。"
        parameters: dict = Field(default_factory=lambda: {
            "type": "object",
            "properties": {
                "dataset": {"type": "string"},
                "format": {"type": "string", "enum": ["html", "pdf"]},
                "title": {"type": "string", "maxLength": 80},
            },
            "required": ["dataset", "format"],
            "additionalProperties": False,
        })

        async def call(self, context, dataset, format: str, title="玩家活动报告"):
            nonlocal attachment
            if dataset not in datasets or format not in {"html", "pdf"}:
                return "请选择本轮有效的查询编号和 html 或 pdf 格式。"
            if attachment is not None:
                return "本次运行已经生成一个报告文件。"
            path = Path(directory) / f"player-activity.{format}"
            await asyncio.to_thread(render_report, path, datasets[dataset], title, format)
            attachment = path
            return "报告文件已生成，插件会随回复发送。"

    provider = await context.get_current_chat_provider_id(event.unified_msg_origin)
    if not provider:
        raise ActivityError("当前会话尚未配置 AI 模型。")
    response = await context.tool_loop_agent(
        event=event,
        chat_provider_id=provider,
        prompt=("查询后简短回答，用主服和生电服。仅报告已查到的破坏、放置，"
                "区分缺失和零。相对日期可先查服务器当天。未指定日期的报告和全部记录用 scope=all 汇总，再渲染。对于指定但无法确定的单服，先问主服还是生电服。"
                f"用户请求：{prompt}"),
        tools=ToolSet([QueryActivity(), RenderActivity()]),
        max_steps=5,
        tool_call_timeout=30,
    )
    return response.completion_text, attachment
