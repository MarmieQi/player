"""Scoped client for the player's MCP Streamable HTTP endpoint."""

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
    def __init__(self, url: str, secret: str):
        self.url = url
        self.secret = secret.encode("utf-8")

    async def query(self, player_id: str, arguments: dict, *, trend: bool) -> dict:
        if not self.url or len(self.secret) < 32:
            raise ActivityError("请填写玩家 MCP 地址和后台的插件密钥。")
        payload = _encode(json.dumps(
            {"aud": "player-mcp-v1", "sub": player_id, "exp": int(time.time()) + 90},
            ensure_ascii=False,
        ).encode("utf-8"))
        signature = _encode(hmac.new(self.secret, payload.encode("ascii"), hashlib.sha256).digest())
        headers = {
            "Authorization": f"Bearer {payload}.{signature}",
            "Accept": "application/json, text/event-stream",
        }
        try:
            async with httpx.AsyncClient(headers=headers, timeout=25) as client:
                initialized = await self._request(
                    client, "initialize", 1,
                    {"protocolVersion": "2025-11-25", "capabilities": {},
                     "clientInfo": {"name": "astrbot-player-stats", "version": "1.0.0"}},
                )
                client.headers["MCP-Protocol-Version"] = initialized["protocolVersion"]
                await self._request(client, "notifications/initialized", None)
                result = await self._request(client, "tools/call", 2, {
                    "name": "get_my_activity_trend" if trend else "get_my_activity",
                    "arguments": arguments,
                })
        except (httpx.HTTPError, ValueError, KeyError, TypeError) as exc:
            raise ActivityError("玩家统计服务返回异常，请稍后重试。") from exc
        if result.get("isError"):
            blocks = result.get("content", [])
            raise ActivityError(blocks[0].get("text", "查询失败。") if blocks else "查询失败。")
        data = result.get("structuredContent")
        if not isinstance(data, dict) or not isinstance(data.get("servers"), list):
            raise ActivityError("玩家统计服务返回了无法识别的数据。")
        for server in data["servers"]:
            server["serverName"] = server_label(server["serverId"])
        return data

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
