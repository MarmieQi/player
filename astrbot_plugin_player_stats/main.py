import asyncio
import inspect
import json
import math
from datetime import date, datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Any

import httpx
import websockets
from astrbot.api import AstrBotConfig, logger
from astrbot.api.event import AstrMessageEvent, MessageChain, filter
from astrbot.api.message_components import File
from astrbot.api.star import Context, Star, register
from astrbot.core.star.filter.command import GreedyStr

from .activity_agent import activity_arguments, activity_json, compact_activity
from .activity_client import ActivityClient, ActivityError
from .activity_reports import render_markdown_report
from .server_names import SERVER_NAMES, server_label


@register(
    "player_stats",
    "Codex",
    "查询 Minecraft 玩家在主服和生电服的方块统计",
    "0.17.3",
)

class PlayerStatsPlugin(Star):
    SERVERS = tuple(SERVER_NAMES.items())
    DEFAULT_LOG_QUERY_SERVER_ALIASES = {
        "main": "主服,1服,一服,main",
        "sub": "生电服,生电,2服,二服,副服,sub",
    }

    def __init__(self, context: Context, config: AstrBotConfig):
        super().__init__(context)
        self.config = config
        self._xray_group_task = None
        self._last_xray_ws_error = ""
        self._log_query_usage: dict[str, list[datetime]] = {}
        self._recent_log_query_events: dict[str, datetime] = {}
        self._mcp_client: ActivityClient | None = None
        self._mcp_client_key: tuple[str, str] | None = None
        self._start_xray_group_task_if_needed()

    def _start_xray_group_task_if_needed(self):
        if not self._config_bool("enable_xray_group_send", False):
            return
        if not self._xray_group_target():
            logger.warning("xray group sender is enabled but xray_group_id is empty; background sender not started")
            return
        try:
            self._xray_group_task = asyncio.create_task(self._xray_group_sender_loop())
            self._xray_group_task.add_done_callback(self._on_xray_group_task_done)
        except RuntimeError as ex:
            logger.warning(f"start xray group sender loop failed: {ex}")

    def _on_xray_group_task_done(self, task: asyncio.Task):
        if task.cancelled():
            return
        try:
            task.result()
        except Exception as ex:
            logger.warning(f"xray group sender stopped unexpectedly: {ex}")

    @filter.command("绑定游戏id", alias={"绑定游戏ID", "绑定id", "绑定ID"})
    async def bind_game_id(self, event: AstrMessageEvent, game_id: GreedyStr):
        """绑定 QQ 用户和游戏 ID。例如 /绑定游戏id Steve。"""
        game_id = self._normalize_game_id(str(game_id))
        if not game_id:
            yield event.plain_result("请输入游戏 ID，例如：/绑定游戏id Steve\n注意：/绑定游戏id 和 Steve 中间要有空格。")
            return

        cooldown_message = await self._rebind_cooldown_message(event)
        if cooldown_message:
            yield event.plain_result(cooldown_message)
            return

        check = await self._check_player_exists(game_id)
        if not check["ok"]:
            yield event.plain_result(check["message"])
            return

        canonical_game_id = check.get("player_name") or game_id
        await self.put_kv_data(self._binding_key(event), canonical_game_id)
        await self.put_kv_data(self._rebind_cooldown_key(event), "")
        servers = "、".join(check.get("servers") or [])
        yield event.plain_result(
            f"已绑定游戏 ID：{canonical_game_id}\n"
            f"已查询到玩家数据：{servers}\n"
            "之后发送 /我的游戏信息 即可查询。"
        )

    @filter.llm_tool(name="get_my_player_activity")
    async def ai_activity_report(
        self, event: AstrMessageEvent, from_date: str = "", to_date: str = "",
        server_id: str = "all", trend: bool = False, scope: str = "",
    ) -> str:
        """查询当前玩家的破坏和放置统计，用主服、生电服简短回复。指定单服却无法判断时先问。

        Args:
            from_date(string): 起始日期 YYYY-MM-DD，两端均空时查今天
            to_date(string): 结束日期 YYYY-MM-DD，包含当天
            server_id(string): main 为主服，sub 为生电服，all 为两服
            trend(boolean): 比较日期或请求趋势时才设为 true
            scope(string): 全部游玩记录用 all，明确查今天或指定区间用 range
        """
        try:
            client, player_id = await self._activity_access(event)
            args = activity_arguments(from_date, to_date, server_id, scope)
            data = await client.query(player_id, args, trend=trend and scope != "all")
            return activity_json(compact_activity(data))
        except ActivityError as exc:
            return str(exc)
        except Exception as exc:
            logger.warning("玩家活动查询失败，错误类型 %s", type(exc).__name__)
            return "玩家活动暂时无法查询。"

    @filter.llm_tool(name="export_player_report")
    async def ai_export_player_report(
        self, event: AstrMessageEvent, content: str, format: str = "pdf", title: str = "玩家活动报告",
    ) -> str:
        """将已整理好的 Markdown 报告渲染为美观的 PDF 或 HTML 文件并发送给玩家。

        导出玩家统计、挖矿或活动报告文件时直接调用本工具（无需读取 skills/pdf/SKILL.md 或使用沙盒工具），本工具会自动渲染并发送文件。
        编写 content 时只保留玩家关心的数据与结论，省略空日期或内部技术状态；必须严格使用工具返回的真实数据。

        Args:
            content(string): 结构化 Markdown 正文，支持标题、列表、表格、加粗和引用块
            format(string): 导出格式，pdf 或 html，默认 pdf
            title(string): 报告标题
        """
        report_format = (format or "pdf").strip().lower()
        if report_format not in ("pdf", "html"):
            return "文件格式请选择 pdf 或 html。"
        markdown_text = (content or "").strip()
        if not markdown_text:
            return "报告正文不能为空。"
        if len(markdown_text) > 30000:
            return "报告内容过长，请精简后再导出。"
        try:
            await self._activity_access(event)
            with TemporaryDirectory(prefix="player-activity-") as directory:
                attachment = Path(directory) / f"player-report.{report_format}"
                await asyncio.to_thread(render_markdown_report, attachment, markdown_text, title, report_format)
                await event.send(MessageChain(chain=[File(name=attachment.name, file=str(attachment))]))
            return "报告已生成并发送。"
        except ActivityError as exc:
            return str(exc)
        except Exception as exc:
            logger.warning("玩家报告导出失败，错误类型 %s", type(exc).__name__)
            return "玩家报告暂时无法生成，请稍后重试。"

    @filter.llm_tool(name="get_my_player_resources")
    async def ai_player_resources(
        self, event: AstrMessageEvent, category: str = "all",
        from_date: str = "", to_date: str = "", server_id: str = "all", scope: str = "", keyword: str = "",
    ) -> str:
        """查询当前玩家的矿物、原木、树苗采集明细（含当天数据），用主服、生电服简短回复。

        Args:
            category(string): 资源分类，ore（矿物）、wood（原木）、sapling（树苗）或 all（全部）
            from_date(string): 起始日期 YYYY-MM-DD，不填日期时默认查全部历史
            to_date(string): 结束日期 YYYY-MM-DD，包含当天
            server_id(string): main 为主服，sub 为生电服，all 为两服
            scope(string): 全部历史用 all，按区间用 range
            keyword(string): 可选，按中文名或类型关键字过滤（如 钻石、橡木）
        """
        try:
            client, player_id = await self._activity_access(event)
            category = (category or "all").strip().lower()
            if category not in ("all", "ore", "wood", "sapling"):
                return "资源分类请选择 ore、wood、sapling 或 all。"
            effective_scope = scope or ("range" if (from_date or to_date) else "all")
            args = activity_arguments(from_date, to_date, server_id, effective_scope)
            args["category"] = category
            if keyword and keyword.strip():
                args["keyword"] = keyword.strip()
            data = await client.query_resources(player_id, args)
            return activity_json(data)
        except ActivityError as exc:
            return str(exc)
        except Exception as exc:
            logger.warning("玩家资源查询失败，错误类型 %s", type(exc).__name__)
            return "玩家资源统计暂时无法查询。"

    @filter.llm_tool(name="get_my_player_activity_details")
    async def ai_player_activity_details(
        self, event: AstrMessageEvent, server_id: str = "", from_date: str = "", to_date: str = "",
        block: str = "", action: str = "",
    ) -> str:
        """查询单个服务器最多连续 7 天的脱敏行为明细（维度、活跃时段、Top方块或指定方块统计），必须明确指定主服或生电服。

        Args:
            server_id(string): 必填，main 为主服，sub 为生电服；不确定时先问玩家
            from_date(string): 起始日期 YYYY-MM-DD，省略时使用结束日期或今天
            to_date(string): 结束日期 YYYY-MM-DD，包含当天，最多连续 7 天
            block(string): 可选，按方块中文名、英文 ID 或关键字过滤（如 黑曜石、钻石矿、obsidian）
            action(string): 可选，按行为过滤（如 破坏方块、放置方块、放入容器、从容器取出）
        """
        try:
            client, player_id = await self._activity_access(event)
            sid = (server_id or "").strip()
            if sid not in ("main", "sub"):
                return "明细查询请先确认要查主服（main）还是生电服（sub）。"
            args = {"serverId": sid}
            if from_date and from_date.strip():
                args["fromDate"] = from_date.strip()
            if to_date and to_date.strip():
                args["toDate"] = to_date.strip()
            if block and block.strip():
                args["block"] = block.strip()
            if action and action.strip():
                args["action"] = action.strip()
            data = await client.query_activity_details(player_id, args)
            return activity_json(data)
        except ActivityError as exc:
            return str(exc)
        except Exception as exc:
            logger.warning("玩家明细查询失败，错误类型 %s", type(exc).__name__)
            return "玩家行为明细暂时无法查询。"

    @filter.llm_tool(name="get_my_player_milestones")
    async def ai_player_milestones(
        self, event: AstrMessageEvent, server_id: str = "all",
    ) -> str:
        """查询当前玩家的首次上线时间与历史里程碑达成记录，用主服、生电服简短回复。

        Args:
            server_id(string): main 为主服，sub 为生电服，all 为两服
        """
        try:
            client, player_id = await self._activity_access(event)
            sid = (server_id or "all").strip()
            if sid not in ("main", "sub", "all"):
                return "服务器请选择 main、sub 或 all。"
            data = await client.query_milestones(player_id, {"serverId": sid})
            return activity_json(data)
        except ActivityError as exc:
            return str(exc)
        except Exception as exc:
            logger.warning("玩家里程碑查询失败，错误类型 %s", type(exc).__name__)
            return "玩家里程碑记录暂时无法查询。"

    @filter.llm_tool(name="get_today_group_chat")
    async def ai_today_group_chat(
        self, event: AstrMessageEvent, player: str = "", keyword: str = "",
        from_time: str = "", to_time: str = "", page: int = 1, limit: int = 100,
    ) -> str:
        """查询当天的群服公屏聊天记录（紧凑格式，默认返回最新 100 条；若 hasMore 为 true 可调 page 往前翻，或用 from_time/to_time 按时段查询）。

        Args:
            player(string): 可选，按发言玩家的游戏 ID 筛选（不区分大小写）
            keyword(string): 可选，按聊天关键词筛选
            from_time(string): 可选，当天起始时间 HH:MM（例如 20:00）
            to_time(string): 可选，当天结束时间 HH:MM（例如 22:30）
            page(number): 页码，从 1 开始（1 为最新一页，2 往前翻），默认 1
            limit(number): 每页最多返回条数，1 至 200，默认 100
        """
        try:
            client, player_id = await self._activity_access(event)
            try:
                safe_limit = int(limit)
            except (TypeError, ValueError):
                safe_limit = 100
            try:
                safe_page = int(page)
            except (TypeError, ValueError):
                safe_page = 1
            if safe_limit < 1 or safe_limit > 200:
                return "返回条数请控制在 1 到 200 条之间。"
            if safe_page < 1:
                return "页码须大于等于 1。"
            args: dict[str, Any] = {"page": safe_page, "limit": safe_limit}
            if player and player.strip():
                args["player"] = player.strip()
            if keyword and keyword.strip():
                args["keyword"] = keyword.strip()
            if from_time and from_time.strip():
                args["fromTime"] = from_time.strip()
            if to_time and to_time.strip():
                args["toTime"] = to_time.strip()
            data = await client.query_today_group_chat(player_id, args)
            return activity_json(data)
        except ActivityError as exc:
            return str(exc)
        except Exception as exc:
            logger.warning("当天群服聊天查询失败，错误类型 %s", type(exc).__name__)
            return "当天群服聊天记录暂时无法查询。"

    async def _activity_access(self, event: AstrMessageEvent) -> tuple[ActivityClient, str]:
        if not self._config_bool("enable_activity_agent", False):
            raise ActivityError("玩家活动报告尚未启用。")
        groups = self.config.get("activity_group_allowlist", [])
        if isinstance(groups, str):
            groups = groups.splitlines()
        allowed_groups = {str(group).strip() for group in (groups or [])}
        if self._is_group_message(event) and self._event_group_id(event) not in allowed_groups:
            raise ActivityError("当前群聊未开放玩家活动查询。")
        player_id = await self.get_kv_data(self._binding_key(event), "")
        if not player_id:
            raise ActivityError("请先使用 /绑定游戏id 游戏ID。")
        url = self.config.get("activity_mcp_url", "").strip()
        secret = str(self.config.get("api_key", "")).strip()
        key = (url, secret)
        if self._mcp_client is None or self._mcp_client_key != key:
            if self._mcp_client is not None:
                await self._mcp_client.aclose()
            client = ActivityClient(url, secret)
            await client.__aenter__()
            self._mcp_client = client
            self._mcp_client_key = key
        return self._mcp_client, player_id

    @filter.command("我的游戏信息", alias={"我的信息", "我的统计", "方块统计"})
    async def my_game_stats(self, event: AstrMessageEvent):
        """查询自己的主服和生电服统计。"""
        bound_game_id = await self.get_kv_data(self._binding_key(event), "")
        if not bound_game_id:
            yield event.plain_result(
                "还没有绑定游戏 ID\n"
                "请先发送：/绑定游戏id 游戏id\n"
                "使用示例：/绑定游戏id Steve\n"
                "注意：/绑定游戏id 和 Steve 中间要有空格\n"
                "绑定成功后再发送：/我的游戏信息"
            )
            return

        message, query_succeeded = await self._query_and_format_all(bound_game_id)
        if query_succeeded:
            await self._start_rebind_cooldown(event)
        yield event.plain_result(message)

    @filter.command("肝帝榜", alias={"排行榜", "方块排行榜"})
    async def player_rankings(self, event: AstrMessageEvent):
        """查询主服和生电服玩家方块行为排行榜。"""
        if not self._config_bool("enable_rankings", True):
            yield event.plain_result("肝帝榜命令已关闭。")
            return
        yield event.plain_result(await self._query_and_format_rankings())

    @filter.command("活跃榜", alias={"活跃玩家", "最近活跃"})
    async def active_rankings(self, event: AstrMessageEvent):
        """查询最近 N 天的主服和生电服活跃玩家。"""
        if not self._config_bool("enable_active_rankings", True):
            yield event.plain_result("活跃榜命令已关闭。")
            return
        yield event.plain_result(await self._query_and_format_active_rankings())

    @filter.command("查日志", alias={"坐标日志", "查坐标日志"})
    async def query_coordinate_logs(self, event: AstrMessageEvent, args: GreedyStr):
        """按指定服务器的交互坐标查询公开日志。例如 /查日志 主服 -191 -34 750。"""
        if not self._is_log_query_whitelisted(event):
            logger.info(
                f"public coordinate log query ignored: sender {event.get_sender_id()} not in whitelist; "
                "add this sender id to log_query_whitelist if it should be allowed"
            )
            return
        async for result in self._handle_coordinate_log_query(event, str(args)):
            yield result

    @filter.llm_tool(name="query_minecraft_logs")
    async def ai_query_coordinate_logs(
        self,
        event: AstrMessageEvent,
        server: str,
        x: float,
        y: float,
        z: float,
        radius: float = 5,
    ):
        """查询 Minecraft 服务器指定坐标附近的公开交互日志。

        本项目只有主服和生电服。仅当用户明确要求查询其中一个服务器上某个坐标
        附近的方块、容器、桶或其他交互记录，并且已经提供完整 XYZ 坐标时调用。
        未说明服务器、服务器含糊，或要求同时查询两个服务器时，先让用户在主服和生电服中
        明确选择一个；不要猜测，也不要为两个服务器分别调用工具。工具会自动检查绑定状态，
        不要提前询问用户是否绑定；未绑定时工具会返回绑定提示。用户未指定半径时使用默认的
        5 格，不要追问；用户要求精确坐标时使用 0 格。

        Args:
            server(string): 服务器名称，例如主服或生电服
            x(number): X 坐标
            y(number): Y 坐标
            z(number): Z 坐标
            radius(number): 查询半径，省略时为 5，范围 0 到 100
        """
        if not self._is_log_query_whitelisted(event):
            yield event.plain_result(
                "当前用户不在查日志白名单内。请直接告知无法完成该查询，"
                "不要提及白名单、权限或查日志功能。"
            )
            return

        if not self._config_bool("enable_ai_log_query", False):
            yield event.plain_result(
                "AI 自然语言查日志功能当前未启用，请使用 /查日志 命令。"
            )
            return

        raw_args = " ".join(
            (
                str(server),
                str(x),
                str(y),
                str(z),
                str(radius),
            )
        )
        async for result in self._handle_coordinate_log_query(event, raw_args):
            yield result

    async def _handle_coordinate_log_query(self, event: AstrMessageEvent, raw_args: str):
        if not self._config_bool("enable_log_query", True):
            yield event.plain_result("查日志功能已关闭。")
            return
        parsed = self._parse_coordinate_log_args(raw_args)
        if parsed is None:
            yield event.plain_result(self._log_query_usage_text())
            return
        target_server, coords, radius = parsed
        x, y, z = coords
        days = self._public_log_recent_days()
        coord_text = self._format_coord_triplet(x, y, z)
        is_group_admin = await self._can_use_admin_log_query(event)
        whitelist_member = self._is_log_query_whitelist_member(event)
        if is_group_admin:
            mode = "group_admin"
        elif whitelist_member:
            mode = "whitelist_player"
        else:
            mode = "bound_player"

        quota: dict[str, Any] | None = None
        if is_group_admin:
            server = target_server
            query_actor = self._event_sender_label(event)
        else:
            bound_game_id = await self.get_kv_data(self._binding_key(event), "")
            if not bound_game_id:
                yield event.plain_result(
                    "请先绑定游戏 ID 后再查询日志。\n"
                    "绑定示例：/绑定游戏id Steve\n"
                    f"{self._log_query_usage_text()}"
                )
                return

            presence = await self._query_bound_player_presence(bound_game_id)
            if not presence["ok"]:
                yield event.plain_result(presence["message"])
                return
            server = self._find_presence_server(presence["servers"], target_server["serverId"])
            if server is None:
                yield event.plain_result(
                    f"查询失败：绑定的游戏 ID 在 {target_server['serverName']} 没有玩家信息。\n"
                    "请确认服务器名是否正确，或等待数据更新后再尝试查询。"
                    "(数据每天凌晨0~1点自动更新)"
                )
                return

        dedupe_key = self._log_query_dedupe_key(event, target_server["serverId"], coords, radius)
        if self._is_duplicate_log_query(dedupe_key):
            logger.debug(f"duplicate public coordinate log query ignored: {dedupe_key}")
            yield event.plain_result("相同的查日志请求刚刚已经提交，请等待结果，不要重复发送。")
            return

        if not is_group_admin:
            query_actor = presence["player_name"]
            if not whitelist_member:
                quota = self._consume_log_query_quota(presence["player_name"])
                if not quota["ok"]:
                    self._forget_duplicate_log_query(dedupe_key)
                    yield event.plain_result(
                        f"查询次数已用完：每个玩家 1 小时内最多查询 {quota['limit']} 次。\n"
                        f"请约 {quota['reset_minutes']} 分钟后再试。"
                    )
                    return

        yield event.plain_result(
            f"正在查询 {target_server['serverName']} 已同步的最近 {days} 天日志中，请稍等...\n"
            f"交互坐标：{coord_text}，半径：{self._format_coord_value(radius)} 格"
        )

        logger.info(
            f"public coordinate log query started: actor={query_actor} mode={mode} "
            f"server={server['serverId']} days={days} coord={coord_text} "
            f"radius={self._format_coord_value(radius)}"
        )
        try:
            share = await self._create_log_query_share(server["serverId"], x, y, z, radius, days)
            result = share.get("result") or {}
        except Exception as ex:
            self._forget_duplicate_log_query(dedupe_key)
            if quota is not None:
                self._refund_log_query_quota(query_actor, quota.get("usage_at"))
            error = self._first_error_message([ex])
            yield event.plain_result(error or "查询失败：机器人插件内部错误，请看 AstrBot 日志。")
            return

        logger.info(
            f"public coordinate log query finished: actor={query_actor} mode={mode} "
            f"server={server['serverId']} matched={int(result.get('matchedRows') or 0)}"
        )
        if not is_group_admin:
            await self._start_rebind_cooldown(event)
        lines = [
            f"交互坐标日志：{coord_text}",
            f"查询半径：{self._format_coord_value(radius)} 格",
            f"服务器：{server['serverName']}",
            f"查询者：{query_actor}",
            f"查询范围：{self._format_public_log_date_range(result, days)}",
        ]
        if quota is not None:
            lines.append(f"1小时内剩余查询次数：{quota['remaining']}/{quota['limit']}")
        matched_rows = int(result.get("matchedRows") or 0)
        share_link = self._log_query_share_link(share)
        if matched_rows and share_link:
            lines.extend(["", f"查看服务器日志（共 {matched_rows:,} 条）：{share_link}", f"链接{self._share_ttl_text(share)}内有效"])
        elif not matched_rows:
            lines.extend(["", str(result.get("message") or "没有匹配日志")])
        else:
            lines.extend(["", "查询成功，但未能生成详情链接，请联系管理员检查分享地址配置。"])
        yield event.plain_result("\n".join(lines))

    async def _query_and_format_all(self, game_id: str) -> tuple[str, bool]:
        tasks = [self._fetch_player_stats(game_id, server_id) for server_id, _ in self.SERVERS]
        results = await asyncio.gather(*tasks, return_exceptions=True)

        for result in results:
            if isinstance(result, httpx.ConnectError):
                return "查询失败：统计后端没有连接上，请确认 player-stats 后端正在运行。", False
            if isinstance(result, httpx.TimeoutException):
                return "查询失败：统计后端响应超时。", False
            if isinstance(result, httpx.HTTPStatusError) and result.response.status_code != 404:
                logger.warning(f"player stats api error: {result.response.status_code} {result.response.text}")
                if result.response.status_code == 401:
                    return "查询失败：统计后端拒绝访问，请在 AstrBot 插件配置里填写插件密钥 api_key。", False
                return f"查询失败：统计后端返回 {result.response.status_code}。", False
            if isinstance(result, Exception) and not isinstance(result, httpx.HTTPStatusError):
                logger.exception(f"query player stats failed: {result}")
                return "查询失败：机器人插件内部错误，请看 AstrBot 日志。", False

        lines = [f"玩家：{game_id}"]
        has_data = False
        for (server_id, server_name), result in zip(self.SERVERS, results, strict=True):
            if isinstance(result, httpx.HTTPStatusError) and result.response.status_code == 404:
                lines.extend(["", f"{server_name}：暂无数据"])
                continue
            has_data = True
            lines.extend(["", self._format_server_stats(server_name, result)])
        if has_data:
            share_info = await self._create_share_link(game_id)
            if share_info:
                lines.extend(["", f"详细足迹：{share_info['link']}", f"链接{share_info['ttl_text']}内有效"])
        return "\n".join(lines), has_data

    async def _query_and_format_rankings(self) -> str:
        limit = self._ranking_limit()
        from_date = str(self.config.get("from_date", "")).strip()
        to_date = str(self.config.get("to_date", "")).strip()

        share_info = await self._create_ranking_share_link("total", limit, from_date, to_date)
        if not share_info:
            return "查询失败：无法生成排行榜链接，请稍后重试。"

        return "\n".join([
            f"肝帝榜 Top {limit}",
            "按破坏+放置合计排序",
            f"查看排名：{share_info['link']}",
            f"链接{share_info['ttl_text']}内有效",
        ])

    async def _query_and_format_active_rankings(self) -> str:
        limit = self._ranking_limit()
        active_days = self._active_days()
        today = date.today()
        from_date = today - timedelta(days=active_days - 1)
        to_date = today

        share_info = await self._create_ranking_share_link(
            "active", limit, from_date.isoformat(), to_date.isoformat()
        )
        if not share_info:
            return "查询失败：无法生成活跃榜链接，请稍后重试。"

        effective_from = share_info.get("from_date") or from_date.isoformat()
        effective_to = share_info.get("to_date") or to_date.isoformat()
        return "\n".join([
            f"最近 {active_days} 天活跃玩家 Top {limit}",
            f"统计范围：{effective_from} 至 {effective_to}",
            "按破坏+放置合计排序",
            f"查看排名：{share_info['link']}",
            f"链接{share_info['ttl_text']}内有效",
        ])

    async def _fetch_player_stats(self, game_id: str, server_id: str) -> dict[str, Any]:
        base_url = self._api_base_url()
        timeout_seconds = float(self.config.get("timeout_seconds", 8))
        params: dict[str, str] = {
            "serverId": server_id,
            "playerName": game_id,
        }

        from_date = str(self.config.get("from_date", "")).strip()
        to_date = str(self.config.get("to_date", "")).strip()
        if from_date:
            params["from"] = from_date
        if to_date:
            params["to"] = to_date

        async with httpx.AsyncClient(timeout=timeout_seconds) as client:
            response = await client.get(
                f"{base_url}/api/stats/player",
                params=params,
                headers=self._auth_headers(),
            )
            response.raise_for_status()
            return response.json()

    async def _check_player_exists(self, game_id: str) -> dict[str, Any]:
        try:
            result = await self._fetch_player_presence(game_id)
        except httpx.HTTPStatusError as ex:
            if ex.response.status_code == 404:
                return {
                    "ok": False,
                    "message": (
                        f"绑定失败!没有这个玩家信息：{game_id}\n"
                        "请确认大小写和游戏内名字是否正确，或等待数据更新后再尝试绑定。"
                        "(数据每天凌晨0~1点自动更新)"
                    ),
                }
            logger.warning(f"check player presence api error: {ex.response.status_code} {ex.response.text}")
            if ex.response.status_code == 401:
                return {
                    "ok": False,
                    "message": "绑定失败：统计后端拒绝访问，请在 AstrBot 插件配置里填写插件密钥 api_key。",
                }
            return {
                "ok": False,
                "message": f"绑定失败：统计后端返回 {ex.response.status_code}。",
            }
        except httpx.ConnectError:
            return {
                "ok": False,
                "message": "绑定失败：统计后端没有连接上，请稍后再试。",
            }
        except httpx.TimeoutException:
            return {
                "ok": False,
                "message": "绑定失败：统计后端响应超时，请稍后再试。",
            }
        except Exception as ex:
            logger.exception(f"check player exists failed: {ex}")
            return {
                "ok": False,
                "message": "绑定失败：机器人插件内部错误，请看 AstrBot 日志。",
            }

        servers = result.get("servers") or []
        found_servers = [
            server_label(server.get("serverId"), server.get("serverName") or "").strip()
            for server in servers
        ]
        found_servers = [server for server in found_servers if server]
        if not found_servers:
            return {
                "ok": False,
                "message": (
                    f"绑定失败!没有这个玩家信息：{game_id}\n"
                    "请确认大小写和游戏内名字是否正确，或等待数据更新后再尝试绑定。"
                    "(数据每天凌晨0~1点自动更新)"
                ),
            }
        canonical_name = str(result.get("playerName") or "").strip()
        return {
            "ok": True,
            "player_name": canonical_name or game_id,
            "servers": found_servers,
        }

    async def _query_bound_player_presence(self, game_id: str) -> dict[str, Any]:
        try:
            result = await self._fetch_player_presence(game_id)
        except httpx.HTTPStatusError as ex:
            if ex.response.status_code == 404:
                return {
                    "ok": False,
                    "message": (
                        f"查询失败：绑定的游戏 ID 没有这个玩家信息：{game_id}\n"
                        "请重新绑定，或等待数据更新后再尝试查询。"
                        "(数据每天凌晨0~1点自动更新)"
                    ),
                }
            logger.warning(f"check bound player presence api error: {ex.response.status_code} {ex.response.text}")
            if ex.response.status_code == 401:
                return {
                    "ok": False,
                    "message": "查询失败：统计后端拒绝访问，请在 AstrBot 插件配置里填写插件密钥 api_key。",
                }
            return {
                "ok": False,
                "message": f"查询失败：统计后端返回 {ex.response.status_code}。",
            }
        except httpx.ConnectError:
            return {
                "ok": False,
                "message": "查询失败：统计后端没有连接上，请稍后再试。",
            }
        except httpx.TimeoutException:
            return {
                "ok": False,
                "message": "查询失败：统计后端响应超时，请稍后再试。",
            }
        except Exception as ex:
            logger.exception(f"check bound player exists failed: {ex}")
            return {
                "ok": False,
                "message": "查询失败：机器人插件内部错误，请看 AstrBot 日志。",
            }

        servers = []
        for server in result.get("servers") or []:
            server_id = str(server.get("serverId") or "").strip()
            if not server_id:
                continue
            servers.append({
                "serverId": server_id,
                "serverName": server_label(server_id, server.get("serverName") or "").strip(),
            })
        if not servers:
            return {
                "ok": False,
                "message": (
                    f"查询失败：绑定的游戏 ID 没有这个玩家信息：{game_id}\n"
                    "请重新绑定，或等待数据更新后再尝试查询。"
                    "(数据每天凌晨0~1点自动更新)"
                ),
            }
        return {
            "ok": True,
            "player_name": str(result.get("playerName") or game_id).strip(),
            "servers": servers,
        }

    async def _fetch_player_presence(self, game_id: str) -> dict[str, Any]:
        base_url = self._api_base_url()
        timeout_seconds = float(self.config.get("timeout_seconds", 8))
        params: dict[str, str] = {
            "playerName": game_id,
        }

        async with httpx.AsyncClient(timeout=timeout_seconds) as client:
            response = await client.get(
                f"{base_url}/api/stats/player-presence",
                params=params,
                headers=self._auth_headers(),
            )
            response.raise_for_status()
            return response.json()

    async def _create_log_query_share(
        self, server_id: str, x: float, y: float, z: float, radius: float, days: int
    ) -> dict[str, Any]:
        base_url = self._api_base_url()
        timeout_seconds = self._public_log_timeout_seconds()
        body = {
            "serverId": server_id,
            "x": x,
            "y": y,
            "z": z,
            "radius": radius,
            "days": days,
        }

        async with httpx.AsyncClient(timeout=timeout_seconds) as client:
            response = await client.post(
                f"{base_url}/api/share/log-query-tokens",
                json=body,
                headers=self._auth_headers(),
            )
            response.raise_for_status()
            return response.json()

    def _log_query_share_link(self, data: dict[str, Any]) -> str:
        share_path = str(data.get("sharePath") or "").strip()
        if share_path:
            return f"{self._share_base_url()}/{share_path.lstrip('/')}"
        token = str(data.get("token") or "").strip()
        if token:
            return f"{self._share_base_url()}/share/logs/{token}"
        return ""

    async def _create_share_link(self, game_id: str) -> dict[str, str]:
        base_url = self._api_base_url()
        share_base_url = self._share_base_url()
        timeout_seconds = float(self.config.get("timeout_seconds", 8))
        try:
            async with httpx.AsyncClient(timeout=timeout_seconds) as client:
                response = await client.post(
                    f"{base_url}/api/share/tokens",
                    json={"playerName": game_id},
                    headers=self._auth_headers(),
                )
                response.raise_for_status()
                data = response.json()
        except Exception as ex:
            logger.warning(f"create player share link failed: {ex}")
            return {}

        link = ""
        share_path = str(data.get("sharePath") or "").strip()
        if share_path:
            link = f"{share_base_url}/{share_path.lstrip('/')}"
        else:
            token = str(data.get("token") or "").strip()
            if token:
                link = f"{share_base_url}/share/{token}"
        if not link:
            return {}
        return {
            "link": link,
            "ttl_text": self._share_ttl_text(data),
        }

    async def _create_ranking_share_link(
        self, ranking_type: str, limit: int, from_date: str, to_date: str
    ) -> dict[str, str]:
        base_url = self._api_base_url()
        share_base_url = self._share_base_url()
        timeout_seconds = float(self.config.get("timeout_seconds", 8))
        body: dict[str, object] = {"type": ranking_type, "limit": limit}
        if from_date:
            body["fromDate"] = from_date
        if to_date:
            body["toDate"] = to_date
        try:
            async with httpx.AsyncClient(timeout=timeout_seconds) as client:
                response = await client.post(
                    f"{base_url}/api/share/ranking-tokens",
                    json=body,
                    headers=self._auth_headers(),
                )
                response.raise_for_status()
                data = response.json()
        except Exception as ex:
            logger.warning(f"create ranking share link failed: {ex}")
            return {}

        link = ""
        share_path = str(data.get("sharePath") or "").strip()
        if share_path:
            link = f"{share_base_url}/{share_path.lstrip('/')}"
        else:
            token = str(data.get("token") or "").strip()
            if token:
                link = f"{share_base_url}/share/ranking/{token}"
        if not link:
            return {}
        result = {
            "link": link,
            "ttl_text": self._share_ttl_text(data),
        }
        if data.get("fromDate"):
            result["from_date"] = str(data["fromDate"])
        if data.get("toDate"):
            result["to_date"] = str(data["toDate"])
        return result

    async def _xray_group_sender_loop(self):
        while True:
            if not self._config_bool("enable_xray_group_send", False):
                await asyncio.sleep(self._xray_group_poll_seconds())
                continue
            if not self._xray_group_target():
                await asyncio.sleep(self._xray_group_poll_seconds())
                continue
            if self._config_bool("enable_xray_group_ws", True):
                try:
                    await self._xray_group_ws_loop()
                except asyncio.CancelledError:
                    raise
                except Exception as ex:
                    error_text = str(ex)
                    if error_text != self._last_xray_ws_error:
                        logger.warning(f"xray group websocket disconnected, will retry: {ex}")
                        self._last_xray_ws_error = error_text
                    else:
                        logger.debug(f"xray group websocket still unavailable: {ex}")
                    await asyncio.sleep(max(30, self._xray_group_poll_seconds()))
            else:
                await self._send_pending_xray_group_messages()
                await asyncio.sleep(self._xray_group_poll_seconds())

    async def _xray_group_ws_loop(self):
        headers = self._auth_headers()
        if not headers.get("X-Player-Stats-Key"):
            raise RuntimeError("api_key is required for xray group websocket")
        connect_kwargs = {
            "ping_interval": 20,
            "ping_timeout": 20,
            "open_timeout": float(self.config.get("timeout_seconds", 8)),
        }
        header_param = "additional_headers"
        try:
            if "additional_headers" not in inspect.signature(websockets.connect).parameters:
                header_param = "extra_headers"
        except (TypeError, ValueError):
            pass
        connect_kwargs[header_param] = headers
        async with websockets.connect(self._xray_group_ws_url(), **connect_kwargs) as websocket:
            await self._send_pending_xray_group_messages()
            async for raw_message in websocket:
                try:
                    message = json.loads(raw_message)
                except json.JSONDecodeError as ex:
                    logger.warning(f"invalid xray websocket message: {ex}")
                    continue
                if isinstance(message, dict):
                    await self._deliver_xray_group_message(message)

    async def _send_pending_xray_group_messages(self):
        try:
            messages = await self._fetch_pending_xray_group_messages()
        except Exception as ex:
            logger.warning(f"fetch xray group messages failed: {ex}")
            return

        for message in messages:
            await self._deliver_xray_group_message(message)

    async def _deliver_xray_group_message(self, message: dict[str, Any]):
        message_id = message.get("id")
        try:
            text = self._format_xray_group_message(message)
            await self._send_xray_group_text(text)
            if message_id is not None:
                await self._mark_xray_group_message(message_id, True, "")
        except Exception as ex:
            logger.warning(f"send xray group message failed: {ex}")
            if message_id is not None:
                try:
                    await self._mark_xray_group_message(message_id, False, str(ex))
                except Exception as mark_ex:
                    logger.warning(f"mark xray group message failed: {mark_ex}")

    async def _fetch_pending_xray_group_messages(self) -> list[dict[str, Any]]:
        base_url = self._api_base_url()
        timeout_seconds = float(self.config.get("timeout_seconds", 8))
        async with httpx.AsyncClient(timeout=timeout_seconds) as client:
            response = await client.get(
                f"{base_url}/api/share/xray-group-messages/pending",
                params={"limit": "5"},
                headers=self._auth_headers(),
            )
            response.raise_for_status()
            data = response.json()
            return data if isinstance(data, list) else []

    async def _mark_xray_group_message(self, message_id: int, success: bool, error_message: str):
        base_url = self._api_base_url()
        timeout_seconds = float(self.config.get("timeout_seconds", 8))
        async with httpx.AsyncClient(timeout=timeout_seconds) as client:
            response = await client.post(
                f"{base_url}/api/share/xray-group-messages/{message_id}/delivery",
                json={"success": success, "errorMessage": error_message},
                headers=self._auth_headers(),
            )
            response.raise_for_status()

    def _format_xray_group_message(self, message: dict[str, Any]) -> str:
        ttl_minutes = int(message.get("ttlMinutes") or 1440)
        risk_level = str(message.get("riskLevel") or "-").strip() or "-"
        return "\n".join([
            "【风险提示】",
            f"服务器：{server_label(message.get('serverId'), message.get('serverName') or '-')}",
            f"分析日期：{self._format_xray_date_range(message.get('fromTime'), message.get('toTime'))}",
            f"玩家：{message.get('playerName') or '-'}",
            f"风险分：{int(message.get('riskScore') or 0)}/100({risk_level})",
            f"稀有矿：{int(message.get('miningSessionRareOreBreaks') or 0)} 个",
            f"追矿证据：{int(message.get('trackingEvidenceCount') or 0)} 次",
            f"十分钟挖取峰值：{int(message.get('peakRareOreWindowCount') or 0)} 个",
            f"查看详情：{self._xray_share_link(message)}",
            f"链接 {self._format_duration_minutes_spaced(ttl_minutes)}内有效",
        ])

    def _xray_share_link(self, message: dict[str, Any]) -> str:
        share_path = str(message.get("sharePath") or "").strip()
        if share_path:
            return f"{self._share_base_url()}/{share_path.lstrip('/')}"
        return self._share_base_url()

    def _xray_group_target(self) -> str:
        return str(self.config.get("xray_group_id", "")).strip()

    async def _send_xray_group_text(self, text: str):
        target = self._xray_group_target()
        if not target:
            raise RuntimeError("xray_group_id is empty")

        if ":" in target:
            await self.context.send_message(target, MessageChain().message(text))
            return

        try:
            await self._send_onebot_group_text(target, text)
            return
        except Exception as onebot_error:
            platform_error = await self._send_platform_group_text(target, text)
            if not platform_error:
                return
            raise RuntimeError(
                f"send_group_msg failed for group {target}: {onebot_error}; "
                f"platform send also failed: {platform_error}"
            ) from onebot_error

    async def _send_platform_group_text(self, group_id: str, text: str) -> str:
        # OneBot-only sending misses platforms like qq_official, where the
        # group id is an openid and no OneBot client exists. Fall back to a
        # GroupMessage UMO routed through every connected platform adapter.
        chain = MessageChain().message(text)
        errors: list[str] = []
        for platform_name in self._platform_names():
            unified_msg_origin = f"{platform_name}:GroupMessage:{group_id}"
            try:
                if await self.context.send_message(unified_msg_origin, chain):
                    return ""
                errors.append(f"{platform_name}: no matching platform")
            except Exception as ex:
                errors.append(f"{platform_name}: {ex}")
        return "; ".join(errors) or "no connected platform found"

    def _platform_names(self) -> list[str]:
        platform_manager = getattr(self.context, "platform_manager", None)
        get_insts = getattr(platform_manager, "get_insts", None)
        if not callable(get_insts):
            return []
        try:
            raw_platforms = get_insts() or []
        except Exception as ex:
            logger.warning(f"discover AstrBot platforms failed: {ex}")
            return []

        names: list[str] = []
        if isinstance(raw_platforms, dict):
            names.extend(str(name) for name in raw_platforms.keys())
        else:
            for platform in raw_platforms:
                meta = getattr(platform, "meta", None)
                platform_id = getattr(meta(), "id", "") if callable(meta) else ""
                if platform_id:
                    names.append(str(platform_id))
        return list(dict.fromkeys(name for name in names if name))

    async def _send_onebot_group_text(self, group_id: str, text: str):
        errors: list[str] = []
        for client in self._discover_onebot_clients():
            try:
                await self._call_onebot_send_group_msg(client, group_id, text)
                return
            except Exception as ex:
                errors.append(f"{type(client).__name__}: {ex}")

        detail = "; ".join(errors[-3:]) if errors else "no OneBot/aiocqhttp client found"
        raise RuntimeError(f"send_group_msg failed for group {group_id}: {detail}")

    def _discover_onebot_clients(self) -> list[Any]:
        clients: list[Any] = []
        seen: set[int] = set()

        def add_client(candidate: Any):
            if candidate is None:
                return
            marker = id(candidate)
            if marker in seen:
                return
            if self._looks_like_onebot_client(candidate):
                seen.add(marker)
                clients.append(candidate)

        platform_manager = getattr(self.context, "platform_manager", None)
        get_insts = getattr(platform_manager, "get_insts", None)
        if callable(get_insts):
            try:
                raw_platforms = get_insts() or []
                platforms = raw_platforms.values() if isinstance(raw_platforms, dict) else raw_platforms
            except Exception as ex:
                logger.warning(f"discover AstrBot platforms failed: {ex}")
                platforms = []

            for platform in platforms:
                add_client(platform)
                get_client = getattr(platform, "get_client", None)
                if callable(get_client):
                    try:
                        add_client(get_client())
                    except Exception as ex:
                        logger.debug(f"get AstrBot platform client failed: {ex}")
                add_client(getattr(platform, "bot", None))
                add_client(getattr(platform, "client", None))

        add_client(getattr(self.context, "bot", None))
        add_client(getattr(self.context, "client", None))
        return clients

    def _looks_like_onebot_client(self, candidate: Any) -> bool:
        if hasattr(candidate, "call_action"):
            return True
        class_name = type(candidate).__name__.lower()
        return "onebot" in class_name or "cqhttp" in class_name

    async def _call_onebot_send_group_msg(self, client: Any, group_id: str, text: str):
        target_group_id = self._onebot_group_id(group_id)
        message = [{"type": "text", "data": {"text": text}}]

        call_action = getattr(client, "call_action", None)
        if callable(call_action):
            attempts = [
                ("send_group_msg", {"group_id": target_group_id, "message": message}),
                ("send_group_msg", {"group_id": target_group_id, "message": text}),
                ("send_msg", {"message_type": "group", "group_id": target_group_id, "message": text}),
            ]
            last_error: Exception | None = None
            for action, payload in attempts:
                try:
                    await self._maybe_await(call_action(action, **payload))
                    return
                except Exception as ex:
                    last_error = ex
            if last_error:
                raise last_error

        send_group_msg = getattr(client, "send_group_msg", None)
        if callable(send_group_msg):
            await self._maybe_await(send_group_msg(group_id=target_group_id, message=text))
            return

        send_msg = getattr(client, "send_msg", None)
        if callable(send_msg):
            await self._maybe_await(send_msg(
                message_type="group",
                group_id=target_group_id,
                message=text,
            ))
            return

        raise RuntimeError("client has no OneBot send method")

    def _onebot_group_id(self, group_id: str) -> int | str:
        group_id = str(group_id).strip()
        if group_id.isdigit():
            return int(group_id)
        return group_id

    async def _maybe_await(self, value: Any) -> Any:
        if inspect.isawaitable(value):
            return await value
        return value

    def _xray_group_poll_seconds(self) -> int:
        try:
            return max(3, min(int(self.config.get("xray_group_poll_seconds", 5)), 60))
        except (TypeError, ValueError):
            return 5

    def _format_xray_date_range(self, from_time: str | None, to_time: str | None) -> str:
        return f"{self._format_short_date(from_time)} - {self._format_short_date(to_time)}"

    def _format_short_date(self, value: str | None) -> str:
        if not value:
            return "-"
        text = str(value)
        try:
            parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
            return parsed.strftime("%Y/%m/%d")
        except ValueError:
            return text[:10].replace("-", "/")

    def _api_base_url(self) -> str:
        raw_base_url = str(self.config.get("api_base_url", "http://127.0.0.1:9493")).strip()
        return (raw_base_url or "http://127.0.0.1:9493").rstrip("/")

    def _xray_group_ws_url(self) -> str:
        base_url = self._api_base_url()
        if base_url.startswith("https://"):
            return "wss://" + base_url[len("https://"):] + "/api/share/xray-group-messages/ws"
        if base_url.startswith("http://"):
            return "ws://" + base_url[len("http://"):] + "/api/share/xray-group-messages/ws"
        return base_url.rstrip("/") + "/api/share/xray-group-messages/ws"

    def _share_base_url(self) -> str:
        raw_share_url = str(self.config.get("share_base_url", "http://127.0.0.1:9493")).strip()
        return (raw_share_url or "http://127.0.0.1:9493").rstrip("/")

    def _first_error_message(self, results: list[Any]) -> str:
        for result in results:
            if isinstance(result, httpx.ConnectError):
                return "查询失败：统计后端没有连接上，请确认 player-stats 后端正在运行。"
            if isinstance(result, httpx.TimeoutException):
                return "查询失败：统计后端响应超时。"
            if isinstance(result, httpx.HTTPStatusError):
                logger.warning(f"player stats api error: {result.response.status_code} {result.response.text}")
                if result.response.status_code == 401:
                    return "查询失败：统计后端拒绝访问，请在 AstrBot 插件配置里填写插件密钥 api_key。"
                return f"查询失败：统计后端返回 {result.response.status_code}。"
            if isinstance(result, Exception):
                logger.exception(f"query player stats failed: {result}")
                return "查询失败：机器人插件内部错误，请看 AstrBot 日志。"
        return ""

    def _auth_headers(self) -> dict[str, str]:
        api_key = str(self.config.get("api_key", "")).strip()
        if api_key:
            return {"X-Player-Stats-Key": api_key}

        token = str(self.config.get("api_token", "")).strip()
        if not token:
            return {}
        if token.lower().startswith("bearer "):
            token = token[7:].strip()
        return {"Authorization": f"Bearer {token}"}

    def _format_server_stats(self, server_name: str, data: dict[str, Any]) -> str:
        broken_count = int(data.get("brokenCount", data.get("digCount", 0)))
        placed_count = int(data.get("placedCount", 0))
        total_count = int(data.get("totalCount", broken_count + placed_count))

        lines = [
            f"{server_name}：",
            f"首次记录：{self._format_time(data.get('firstSeenAt'))}",
            f"统计数据截止于：{self._format_date(data.get('latestLogDate'))}",
            f"破坏方块：{broken_count:,}",
            f"放置方块：{placed_count:,}",
            f"合计行为：{total_count:,}",
        ]

        from_date = data.get("from")
        to_date = data.get("to")
        if from_date or to_date:
            lines.append(f"统计范围：{from_date or '最早'} 至 {to_date or '最新'}")

        return "\n".join(lines)

    def _format_public_log_date_range(self, data: dict[str, Any], days: int) -> str:
        from_date = self._format_short_date(data.get("fromDate"))
        to_date = self._format_short_date(data.get("toDate"))
        if from_date != "-" and to_date != "-":
            return f"{from_date} - {to_date}（按本地日志文件，最近 {days} 天）"
        return f"已同步的最近 {days} 天本地日志"

    def _parse_coordinate_log_args(
        self, raw: str
    ) -> tuple[dict[str, str], tuple[float, float, float], float] | None:
        normalized = (raw or "").replace(",", " ").replace("，", " ").strip()
        parts = [part for part in normalized.split() if part]
        if len(parts) not in {4, 5}:
            return None
        server = self._resolve_log_query_server(parts[0])
        if server is None:
            return None
        try:
            coords = (float(parts[1]), float(parts[2]), float(parts[3]))
        except ValueError:
            return None
        if not all(math.isfinite(value) for value in coords):
            return None
        try:
            radius = float(parts[4]) if len(parts) == 5 else 0.0
        except ValueError:
            return None
        if not math.isfinite(radius) or radius < 0 or radius > 100:
            return None
        return server, coords, radius

    def _log_query_dedupe_key(
        self, event: AstrMessageEvent, server_id: str, coords: tuple[float, float, float], radius: float
    ) -> str:
        coord_part = ",".join(self._format_coord_value(value) for value in coords)
        return (
            f"{event.get_sender_id()}:{self._event_group_id(event)}:{server_id}:"
            f"{coord_part}:{self._format_coord_value(radius)}"
        )

    def _is_duplicate_log_query(self, key: str) -> bool:
        now = datetime.now(timezone.utc)
        ttl = timedelta(seconds=15)
        self._recent_log_query_events = {
            cached_key: cached_at
            for cached_key, cached_at in self._recent_log_query_events.items()
            if now - cached_at <= ttl
        }
        if key in self._recent_log_query_events:
            return True
        self._recent_log_query_events[key] = now
        return False

    def _forget_duplicate_log_query(self, key: str) -> None:
        self._recent_log_query_events.pop(key, None)

    def _is_group_message(self, event: AstrMessageEvent) -> bool:
        return bool(self._event_group_id(event))

    async def _can_use_admin_log_query(self, event: AstrMessageEvent) -> bool:
        return self._is_group_message(event) and await self._is_group_admin(event)

    async def _is_group_admin(self, event: AstrMessageEvent) -> bool:
        if not self._is_group_message(event):
            return False

        # event.role / event.is_admin() represent AstrBot's configured
        # administrators, not the sender's role in the current QQ group.
        for role in self._event_sender_roles(event):
            if role in {"owner", "admin", "administrator", "群主", "管理员"}:
                return True
        for value in self._event_sender_flag_values(event):
            text = str(value).strip().lower()
            if text in {"true", "1", "yes", "owner", "admin", "administrator"}:
                return True

        get_group = getattr(event, "get_group", None)
        if not callable(get_group):
            return False
        try:
            group = await self._maybe_await(get_group())
            if group is None:
                return False
            sender_id = str(event.get_sender_id() or "").strip()
            owner_id = str(self._dict_child(group, "group_owner") or "").strip()
            admin_ids = {
                str(admin_id or "").strip()
                for admin_id in (self._dict_child(group, "group_admins") or [])
            }
            return bool(sender_id) and (sender_id == owner_id or sender_id in admin_ids)
        except Exception as ex:
            logger.debug(f"get AstrBot group member roles failed: {ex}")
        return False

    def _event_group_id(self, event: AstrMessageEvent) -> str:
        get_group_id = getattr(event, "get_group_id", None)
        if callable(get_group_id):
            try:
                group_id = str(get_group_id() or "").strip()
                if group_id:
                    return group_id
            except Exception as ex:
                logger.debug(f"get AstrBot group id failed: {ex}")
        for value in self._event_nested_values(event, ("group_id", "groupId", "group", "channel_id", "guild_id")):
            text = str(value or "").strip()
            if text:
                return text
        return ""

    def _event_sender_label(self, event: AstrMessageEvent) -> str:
        get_sender_name = getattr(event, "get_sender_name", None)
        if callable(get_sender_name):
            try:
                sender_name = str(get_sender_name() or "").strip()
                if sender_name:
                    return sender_name
            except Exception as ex:
                logger.debug(f"get AstrBot sender name failed: {ex}")
        for value in self._event_values_from_sources(
            self._event_sender_sources(event),
            ("nickname", "card", "name", "user_name", "username"),
        ):
            text = str(value or "").strip()
            if text:
                return text
        return str(event.get_sender_id() or "").strip() or "未知用户"

    def _event_sender_roles(self, event: AstrMessageEvent) -> set[str]:
        roles: set[str] = set()
        for value in self._event_values_from_sources(
            self._event_group_member_sources(event),
            ("role", "permission", "user_role", "member_role"),
        ):
            text = str(value or "").strip().lower()
            if text:
                roles.add(text)
        return roles

    def _event_sender_flag_values(self, event: AstrMessageEvent) -> list[Any]:
        return self._event_values_from_sources(
            self._event_group_member_sources(event),
            ("is_admin", "admin", "is_owner", "owner"),
        )

    def _event_group_member_sources(self, event: AstrMessageEvent) -> list[Any]:
        message_obj = getattr(event, "message_obj", None)
        raw_message = getattr(message_obj, "raw_message", None)
        return [
            getattr(message_obj, "sender", None),
            self._dict_child(raw_message, "sender"),
            self._dict_child(raw_message, "member"),
            self._dict_child(raw_message, "author"),
            self._dict_child(raw_message, "user"),
            raw_message,
        ]

    def _event_sender_sources(self, event: AstrMessageEvent) -> list[Any]:
        return [
            *self._event_group_member_sources(event),
            event,
        ]

    def _event_nested_values(self, event: AstrMessageEvent, keys: tuple[str, ...]) -> list[Any]:
        message_obj = getattr(event, "message_obj", None)
        return self._event_values_from_sources([event, message_obj, getattr(message_obj, "raw_message", None)], keys)

    def _event_values_from_sources(self, sources: list[Any], keys: tuple[str, ...]) -> list[Any]:
        values: list[Any] = []
        seen: set[int] = set()

        for source in sources:
            if source is None:
                continue
            marker = id(source)
            if marker in seen:
                continue
            seen.add(marker)
            if isinstance(source, dict):
                for key in keys:
                    if key in source:
                        values.append(source.get(key))
                continue
            for key in keys:
                if hasattr(source, key):
                    try:
                        values.append(getattr(source, key))
                    except Exception:
                        pass
        return values

    def _dict_child(self, value: Any, key: str) -> Any:
        if isinstance(value, dict):
            return value.get(key)
        try:
            return getattr(value, key, None)
        except Exception:
            return None

    def _resolve_log_query_server(self, raw: str) -> dict[str, str] | None:
        value = (raw or "").strip().lower()
        aliases = self._log_query_server_aliases()
        for known_id, known_name in self.SERVERS:
            if value == known_id.lower() or value == known_name.lower() or value in aliases.get(known_id, set()):
                return {"serverId": known_id, "serverName": known_name}
        return None

    def _log_query_server_aliases(self) -> dict[str, set[str]]:
        aliases: dict[str, set[str]] = {}
        for server_id, server_name in self.SERVERS:
            config_key = f"log_query_{server_id}_aliases"
            default_value = self.DEFAULT_LOG_QUERY_SERVER_ALIASES.get(server_id, server_name)
            values = self._split_alias_config(self.config.get(config_key, default_value))
            values.update({server_id.lower(), server_name.lower()})
            aliases[server_id] = values
        return aliases

    def _split_alias_config(self, raw: Any) -> set[str]:
        if isinstance(raw, (list, tuple, set)):
            parts = [str(item) for item in raw]
        else:
            text = str(raw or "")
            for separator in ("，", "、", "|", ";", "；", "/", "\n", "\t", " "):
                text = text.replace(separator, ",")
            parts = text.split(",")
        return {part.strip().lower() for part in parts if part.strip()}

    def _find_presence_server(self, servers: list[dict[str, str]], server_id: str) -> dict[str, str] | None:
        for server in servers:
            if str(server.get("serverId") or "").strip().lower() == server_id.lower():
                return {
                    "serverId": server_id,
                    "serverName": server_label(server_id, server.get("serverName") or "").strip(),
                }
        return None

    def _log_query_usage_text(self) -> str:
        return (
            "用法：/查日志 服务器名 X Y Z [半径]\n"
            "精确坐标：/查日志 主服 -191 -34 750\n"
            "半径范围：/查日志 主服 -191 -34 750 5\n"
            "说明：最后一个数字是半径，可省略，范围 0-100 格。"
        )

    def _is_log_query_whitelisted(self, event: AstrMessageEvent) -> bool:
        if not self._config_bool("enable_log_query_whitelist", False):
            return True
        sender_id = str(event.get_sender_id() or "").strip().lower()
        if not sender_id:
            return False
        return sender_id in self._log_query_whitelist_ids()

    def _is_log_query_whitelist_member(self, event: AstrMessageEvent) -> bool:
        # Only members admitted by an enabled whitelist get quota exemption;
        # when the whitelist is off, _is_log_query_whitelisted passes everyone.
        return self._config_bool("enable_log_query_whitelist", False) and self._is_log_query_whitelisted(event)

    def _log_query_whitelist_ids(self) -> set[str]:
        return self._split_alias_config(self.config.get("log_query_whitelist", []))

    def _consume_log_query_quota(self, game_id: str) -> dict[str, Any]:
        limit = self._public_log_hourly_limit()
        key = (game_id or "").strip().lower()
        now = datetime.now(timezone.utc)
        cutoff = now - timedelta(hours=1)
        bucket = [value for value in self._log_query_usage.get(key, []) if value > cutoff]
        if len(bucket) >= limit:
            reset_seconds = max(60, int((bucket[0] + timedelta(hours=1) - now).total_seconds()))
            self._log_query_usage[key] = bucket
            return {
                "ok": False,
                "limit": limit,
                "remaining": 0,
                "reset_minutes": max(1, (reset_seconds + 59) // 60),
            }
        bucket.append(now)
        self._log_query_usage[key] = bucket
        return {
            "ok": True,
            "limit": limit,
            "remaining": max(0, limit - len(bucket)),
            "reset_minutes": 0,
            "usage_at": now,
        }

    def _refund_log_query_quota(self, game_id: str, usage_at: Any) -> None:
        if not isinstance(usage_at, datetime):
            return
        key = (game_id or "").strip().lower()
        bucket = self._log_query_usage.get(key, [])
        self._log_query_usage[key] = [value for value in bucket if value != usage_at]

    def _ranking_limit(self) -> int:
        try:
            return max(1, min(int(self.config.get("ranking_limit", 10)), 20))
        except (TypeError, ValueError):
            return 10

    def _public_log_hourly_limit(self) -> int:
        try:
            return max(1, min(int(self.config.get("log_query_hourly_limit", 5)), 60))
        except (TypeError, ValueError):
            return 5

    def _public_log_recent_days(self) -> int:
        try:
            return max(1, min(int(self.config.get("log_query_recent_days", 7)), 365))
        except (TypeError, ValueError):
            return 7

    def _public_log_timeout_seconds(self) -> float:
        try:
            return max(10.0, min(float(self.config.get("log_query_timeout_seconds", 60)), 300.0))
        except (TypeError, ValueError):
            return 60.0

    def _active_days(self) -> int:
        try:
            return max(1, min(int(self.config.get("active_days", 7)), 90))
        except (TypeError, ValueError):
            return 7

    def _share_ttl_text(self, data: dict[str, Any]) -> str:
        try:
            ttl_minutes = int(data.get("ttlMinutes") or 0)
            if ttl_minutes > 0:
                return self._format_duration_minutes(ttl_minutes)
        except (TypeError, ValueError):
            pass

        expires_at = str(data.get("expiresAt") or "").strip()
        if expires_at:
            try:
                expires = datetime.fromisoformat(expires_at.replace("Z", "+00:00"))
                now = datetime.now(expires.tzinfo or timezone.utc)
                ttl_minutes = max(1, int((expires - now).total_seconds() + 59) // 60)
                return self._format_duration_minutes(ttl_minutes)
            except ValueError:
                pass
        return "1小时"

    def _format_duration_minutes(self, minutes: int) -> str:
        safe_minutes = max(1, int(minutes))
        if safe_minutes % 1440 == 0:
            return f"{safe_minutes // 1440}天"
        if safe_minutes % 60 == 0:
            return f"{safe_minutes // 60}小时"
        if safe_minutes > 60:
            hours = safe_minutes // 60
            rest_minutes = safe_minutes % 60
            return f"{hours}小时{rest_minutes}分钟"
        return f"{safe_minutes}分钟"

    def _format_duration_minutes_spaced(self, minutes: int) -> str:
        safe_minutes = max(1, int(minutes))
        if safe_minutes % 1440 == 0:
            return f"{safe_minutes // 1440} 天"
        if safe_minutes % 60 == 0:
            return f"{safe_minutes // 60} 小时"
        if safe_minutes > 60:
            hours = safe_minutes // 60
            rest_minutes = safe_minutes % 60
            return f"{hours} 小时 {rest_minutes} 分钟"
        return f"{safe_minutes} 分钟"

    def _format_coord_triplet(self, x: float, y: float, z: float) -> str:
        return f"{self._format_coord_value(x)}, {self._format_coord_value(y)}, {self._format_coord_value(z)}"

    def _format_coord_value(self, value: float) -> str:
        if float(value).is_integer():
            return str(int(value))
        return f"{value:g}"

    def _config_bool(self, key: str, default: bool) -> bool:
        value = self.config.get(key, default)
        if isinstance(value, bool):
            return value
        if isinstance(value, str):
            return value.strip().lower() not in {"false", "0", "no", "off", "关闭"}
        return bool(value)

    def _format_date(self, value: str | None) -> str:
        return value or "暂无记录"

    def _format_time(self, value: str | None) -> str:
        if not value:
            return "暂无记录"
        try:
            return datetime.fromisoformat(value.replace("Z", "+00:00")).strftime("%Y-%m-%d %H:%M:%S")
        except ValueError:
            return value

    def _binding_key(self, event: AstrMessageEvent) -> str:
        sender_id = event.get_sender_id()
        return f"player_stats_binding:{sender_id}"

    def _rebind_cooldown_key(self, event: AstrMessageEvent) -> str:
        sender_id = event.get_sender_id()
        # Keep the historical key so existing cooldown records remain valid after upgrades.
        return f"player_stats_last_info_query:{sender_id}"

    async def _start_rebind_cooldown(self, event: AstrMessageEvent) -> None:
        if self._rebind_cooldown_hours() <= 0:
            return
        last_query_key = self._rebind_cooldown_key(event)
        last_query_at = str(await self.get_kv_data(last_query_key, "") or "").strip()
        if not last_query_at:
            await self.put_kv_data(last_query_key, datetime.now(timezone.utc).isoformat())

    async def _rebind_cooldown_message(self, event: AstrMessageEvent) -> str:
        bound_game_id = str(await self.get_kv_data(self._binding_key(event), "") or "").strip()
        if not bound_game_id:
            return ""

        cooldown_hours = self._rebind_cooldown_hours()
        if cooldown_hours <= 0:
            return ""

        raw_last_query_at = str(await self.get_kv_data(self._rebind_cooldown_key(event), "") or "").strip()
        if not raw_last_query_at:
            return ""

        try:
            last_query_at = datetime.fromisoformat(raw_last_query_at.replace("Z", "+00:00"))
        except ValueError:
            logger.warning(f"invalid player stats query timestamp: {raw_last_query_at}")
            return ""

        if last_query_at.tzinfo is None:
            last_query_at = last_query_at.replace(tzinfo=timezone.utc)
        else:
            last_query_at = last_query_at.astimezone(timezone.utc)

        remaining_seconds = cooldown_hours * 3600 - (datetime.now(timezone.utc) - last_query_at).total_seconds()
        if remaining_seconds <= 0:
            return ""

        remaining_minutes = max(1, int((remaining_seconds + 59) // 60))
        return (
            "暂时不能重新绑定游戏 ID。\n"
            f"当前绑定：{bound_game_id}\n"
            f"还需等待约 {self._format_duration_minutes(remaining_minutes)} 后可以重新绑定。"
        )

    def _rebind_cooldown_hours(self) -> int:
        try:
            return max(0, min(int(self.config.get("rebind_cooldown_hours", 24)), 8760))
        except (TypeError, ValueError):
            return 24

    def _normalize_game_id(self, game_id: str | None) -> str:
        normalized = (game_id or "").strip()
        if len(normalized) >= 2 and normalized[0] == normalized[-1] and normalized[0] in {'"', "'"}:
            normalized = normalized[1:-1].strip()
        return normalized

    async def terminate(self):
        """插件卸载时调用。"""
        if self._mcp_client is not None:
            await self._mcp_client.aclose()
            self._mcp_client = None
            self._mcp_client_key = None
        if self._xray_group_task:
            self._xray_group_task.cancel()
            try:
                await self._xray_group_task
            except asyncio.CancelledError:
                pass
