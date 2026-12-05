"""Scoped client for the player's MCP Streamable HTTP endpoint."""

import asyncio
import base64
import hashlib
import hmac
import json
import time

import httpx

from .server_names import server_label


class ActivityError(Exception):
    """A user-safe failure from the statistics service."""


def _encode(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).decode("ascii").rstrip("=")


class ActivityClient:
    def __init__(self, url: str, secret: str, *, client_factory=None):
        self.url = url
        self.secret = secret.encode("utf-8")
        self._client_factory = client_factory or httpx.AsyncClient
        self._client: httpx.AsyncClient | None = None
        self._protocol_version: str | None = None
        self._request_seq = 0
        self._init_lock = asyncio.Lock()

    async def __aenter__(self):
        if self._client is None:
            self._client = self._client_factory(timeout=25)
        return self

    async def __aexit__(self, exc_type, exc, tb):
        await self.aclose()

    async def aclose(self):
        client = self._client
        self._client = None
        self._protocol_version = None
        if client is not None:
            await client.aclose()

    def _next_id(self) -> int:
        self._request_seq += 1
        return self._request_seq

    def _auth_headers(self, player_id: str) -> dict[str, str]:
        payload = _encode(json.dumps(
            {"aud": "player-mcp-v1", "sub": player_id, "exp": int(time.time()) + 90},
            ensure_ascii=False,
        ).encode("utf-8"))
        signature = _encode(hmac.new(self.secret, payload.encode("ascii"), hashlib.sha256).digest())
        headers = {
            "Authorization": f"Bearer {payload}.{signature}",
            "Accept": "application/json, text/event-stream",
        }
        if self._protocol_version:
            headers["MCP-Protocol-Version"] = self._protocol_version
        return headers

    async def _ensure_initialized(self, client: httpx.AsyncClient, player_id: str) -> None:
        if self._protocol_version:
            return
        async with self._init_lock:
            if self._protocol_version:
                return
            initialized = await self._request(
                client, player_id, "initialize", self._next_id(),
                {"protocolVersion": "2025-11-25", "capabilities": {},
                 "clientInfo": {"name": "astrbot-player-stats", "version": "1.0.0"}},
            )
            self._protocol_version = initialized["protocolVersion"]
            await self._request(client, player_id, "notifications/initialized", None)

    async def query(self, player_id: str, arguments: dict, *, trend: bool) -> dict:
        tool_name = "get_my_activity_trend" if trend else "get_my_activity"
        return await self.call_tool(player_id, tool_name, arguments)

    async def query_resources(self, player_id: str, arguments: dict) -> dict:
        return await self.call_tool(player_id, "get_my_resources", arguments)

    async def query_milestones(self, player_id: str, arguments: dict) -> dict:
        return await self.call_tool(player_id, "get_my_milestones", arguments)

    async def query_activity_details(self, player_id: str, arguments: dict) -> dict:
        return await self.call_tool(player_id, "get_my_activity_details", arguments)

    async def query_today_group_chat(self, player_id: str, arguments: dict) -> dict:
        return await self.call_tool(player_id, "get_today_group_chat", arguments)

    async def call_tool(self, player_id: str, tool_name: str, arguments: dict) -> dict:
        if not self.url or len(self.secret) < 32:
            raise ActivityError("请填写玩家 MCP 地址和后台的插件密钥。")
        owned_client = self._client is None
        client = self._client_factory(timeout=25) if owned_client else self._client
        try:
            try:
                await self._ensure_initialized(client, player_id)
                result = await self._request(client, player_id, "tools/call", self._next_id(), {
                    "name": tool_name,
                    "arguments": arguments,
                })
            except (httpx.HTTPError, ValueError, KeyError, TypeError) as exc:
                self._protocol_version = None
                raise ActivityError("玩家统计服务返回异常，请稍后重试。") from exc
        finally:
            if owned_client:
                self._protocol_version = None
                await client.aclose()
        if result.get("isError"):
            blocks = result.get("content", [])
            raise ActivityError(blocks[0].get("text", "查询失败。") if blocks else "查询失败。")
        data = result.get("structuredContent")
        if not isinstance(data, dict):
            raise ActivityError("玩家统计服务返回了无法识别的数据。")
        if isinstance(data.get("servers"), list):
            for server in data["servers"]:
                server["serverName"] = server_label(server["serverId"])
        elif isinstance(data.get("serverId"), str):
            data["serverName"] = server_label(data["serverId"])
        elif isinstance(data.get("rows"), list):
            pass
        else:
            raise ActivityError("玩家统计服务返回了无法识别的数据。")
        return data

    async def _request(self, client, player_id: str, method: str, request_id: int | None, params=None):
        request = {"jsonrpc": "2.0", "method": method}
        if request_id is not None:
            request["id"] = request_id
        if params is not None:
            request["params"] = params
        response = await client.post(self.url, json=request, headers=self._auth_headers(player_id))
        if response.status_code == 401:
            raise ActivityError("插件密钥无效，请从 player 后台复制当前密钥。")
        response.raise_for_status()
        if request_id is None:
            return None
        body = response.json()
        if body.get("id") != request_id or not isinstance(body.get("result"), dict):
            raise ActivityError("玩家 MCP 未返回有效的工具结果。")
        return body["result"]
