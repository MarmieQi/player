"""Compose a scoped Agent run with MCP queries and a local renderer."""

import asyncio
import json
from pathlib import Path


from .activity_client import ActivityError
from .activity_reports import render_report


async def run_activity_agent(context, event, client, player_id, prompt, directory):
    from pydantic import Field
    from pydantic.dataclasses import dataclass

    try:
        from astrbot.api import FunctionTool, ToolSet
    except ImportError:
        from astrbot.core.agent.tool import FunctionTool, ToolSet

    datasets = {}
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
                "trend": {"type": "boolean", "description": "生成分日统计时设为 true"},
            },
            "additionalProperties": False,
        })

        async def call(self, context, from_date="", to_date="", server_id="all", trend=False):
            try:
                data = await client.query(player_id, {
                    "fromDate": from_date, "toDate": to_date, "serverId": server_id,
                }, trend=trend)
            except ActivityError as exc:
                return str(exc)
            reference = str(len(datasets) + 1)
            datasets[reference] = data
            return json.dumps({"dataset": reference, "data": data}, ensure_ascii=False)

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
        prompt=("你负责生成 Minecraft 玩家活动报告。先查询可用数据，再按用户要求回答。服务器显示名固定为主服和生电服，按工具的 serverName 展示，省略内部 ID。"
                "用户使用相对日期且当前服务器日期未知时，先用默认日期查询，读取 serverDate 再计算。只使用工具返回的数字，说明覆盖缺口；没查询到的数据不填零。当前指标仅有破坏与放置，缺少的指标应说明。"
                "如果用户要求 HTML 或 PDF，必须调用渲染工具，确认文件生成后再告知用户。"
                f"用户请求：{prompt}"),
        tools=ToolSet([QueryActivity(), RenderActivity()]),
        max_steps=7,
        tool_call_timeout=30,
    )
    return response.completion_text, attachment
