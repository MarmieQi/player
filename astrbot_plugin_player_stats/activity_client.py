"""Scoped client for the player's MCP Streamable HTTP endpoint."""

import base64
import hashlib
import hmac
import json
import re
import time

import httpx

from .server_names import server_label


class ActivityError(Exception):
    """A user-safe failure from the statistics service."""


def _encode(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).decode("ascii").rstrip("=")


class ActivityClient:
    def __init__(self, url: str, secret: str):
        self.url = url.rstrip("/")
        self.secret = secret.encode("utf-8")

    def _headers(self, player_id: str, actor: str = "") -> dict:
        if not self.url or len(self.secret) < 32:
            raise ActivityError("请填写玩家 MCP 地址和后台的插件密钥。")
        claims = {"aud": "player-mcp-v1", "sub": player_id, "exp": int(time.time()) + 90}
        if actor:
            claims["actor"] = actor
        payload = _encode(json.dumps(claims, ensure_ascii=False).encode("utf-8"))
        signature = _encode(hmac.new(self.secret, payload.encode("ascii"), hashlib.sha256).digest())
        return {
            "Authorization": f"Bearer {payload}.{signature}",
            "Accept": "application/json, text/event-stream",
        }

    async def query(self, player_id: str, arguments: dict, *, trend: bool) -> dict:
        data = await self.call(player_id, "get_my_activity_trend" if trend else "get_my_activity", arguments)
        if not isinstance(data.get("servers"), list):
            raise ActivityError("玩家统计服务返回了无法识别的数据。")
        for server in data["servers"]:
            server["serverName"] = server_label(server["serverId"])
        return data

    async def call(self, player_id: str, name: str, arguments: dict, *, actor: str = "") -> dict:
        try:
            async with httpx.AsyncClient(headers=self._headers(player_id, actor), timeout=25) as client:
                initialized = await self._request(
                    client, "initialize", 1,
                    {"protocolVersion": "2025-11-25", "capabilities": {},
                     "clientInfo": {"name": "astrbot-player-stats", "version": "1.0.0"}},
                )
                client.headers["MCP-Protocol-Version"] = initialized["protocolVersion"]
                await self._request(client, "notifications/initialized", None)
                result = await self._request(client, "tools/call", 2, {"name": name, "arguments": arguments})
        except (httpx.HTTPError, ValueError, KeyError, TypeError) as exc:
            raise ActivityError("玩家服务暂时不可用。") from exc
        if result.get("isError"):
            blocks = result.get("content", [])
            raise ActivityError(blocks[0].get("text", "查询失败。") if blocks else "查询失败。")
        data = result.get("structuredContent")
        if not isinstance(data, dict):
            raise ActivityError("玩家服务返回了无法识别的数据。")
        return data

    async def download(self, player_id: str, actor: str, job_id: str, destination) -> None:
        if not re.fullmatch(r"[0-9a-f]{32}", job_id):
            raise ActivityError("导出任务 ID 无效。")
        try:
            async with httpx.AsyncClient(headers=self._headers(player_id, actor), timeout=30) as client:
                async with client.stream("GET", f"{self.url}/exports/{job_id}") as response:
                    if response.status_code == 404:
                        raise ActivityError("导出任务不存在、无权领取或已到期。")
                    if response.status_code == 409:
                        raise ActivityError("导出还未完成。")
                    response.raise_for_status()
                    if not response.headers.get("Content-Type", "").startswith("text/csv"):
                        raise ActivityError("服务器未返回 CSV 文件。")
                    size = 0
                    with destination.open("wb") as output:
                        async for chunk in response.aiter_bytes(chunk_size=65536):
                            size += len(chunk)
                            if size > 32 << 20:
                                raise ActivityError("CSV 超过下载大小上限。")
                            output.write(chunk)
        except httpx.HTTPError as exc:
            raise ActivityError("暂时无法下载 CSV。") from exc

    async def _request(self, client, method, request_id, params=None):
        request = {"jsonrpc": "2.0", "method": method}
        if request_id is not None:
            request["id"] = request_id
        if params is not None:
            request["params"] = params
        response = await client.post(self.url, json=request)
        if response.status_code == 401:
            raise ActivityError("插件密钥无效，请从 player 后台复制当前密钥。")
        response.raise_for_status()
        if request_id is None:
            return None
        body = response.json()
        if body.get("id") != request_id or not isinstance(body.get("result"), dict):
            raise ActivityError("玩家 MCP 未返回有效的工具结果。")
        return body["result"]
