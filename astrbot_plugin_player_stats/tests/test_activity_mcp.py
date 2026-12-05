import base64
import hashlib
import hmac
import json
import unittest

from astrbot_plugin_player_stats.activity_agent import (
    activity_arguments,
    compact_activity,
)
from astrbot_plugin_player_stats.activity_client import ActivityClient, ActivityError


class _FakeResponse:
    def __init__(self, status_code, body=None):
        self.status_code = status_code
        self._body = body

    def raise_for_status(self):
        if self.status_code >= 400:
            raise RuntimeError(f"http {self.status_code}")

    def json(self):
        return self._body


class _FakeAsyncClient:
    def __init__(self, calls, **kwargs):
        self.calls = calls
        self.closed = False

    async def post(self, url, json=None, headers=None):
        self.calls.append({"url": url, "json": json, "headers": dict(headers or {})})
        method = json["method"]
        req_id = json.get("id")
        if method == "initialize":
            return _FakeResponse(200, {"id": req_id, "result": {"protocolVersion": "2025-11-25"}})
        if method == "notifications/initialized":
            return _FakeResponse(202, None)
        if method == "tools/call":
            tool_name = json["params"]["name"]
            if tool_name == "get_my_activity_details":
                return _FakeResponse(200, {
                    "id": req_id,
                    "result": {
                        "isError": False,
                        "structuredContent": {
                            "serverId": "main",
                            "playerId": "Steve",
                            "matchedRows": 12,
                            "actionCounts": {"破坏方块": 12},
                        },
                    },
                })
            return _FakeResponse(200, {
                "id": req_id,
                "result": {
                    "isError": False,
                    "structuredContent": {
                        "scope": "range",
                        "fromDate": "2026-12-05",
                        "toDate": "2026-12-05",
                        "serverDate": "2026-12-05",
                        "servers": [
                            {"serverId": "main", "counts": {"broken": 10, "placed": 5}, "coverage": "complete", "missingDates": []},
                        ],
                    },
                },
            })
        raise AssertionError(f"unexpected method: {method}")

    async def aclose(self):
        self.closed = True


class ActivityClientTests(unittest.IsolatedAsyncioTestCase):
    SECRET = "0123456789abcdef0123456789abcdef"

    async def test_session_reuses_http_client_and_mcp_handshake(self):
        calls = []
        clients = []

        def factory(**kwargs):
            c = _FakeAsyncClient(calls, **kwargs)
            clients.append(c)
            return c

        async with ActivityClient("https://example.com/mcp/v1", self.SECRET, client_factory=factory) as client:
            first = await client.query("Steve", {"fromDate": "2026-12-05", "toDate": "2026-12-05", "serverId": "main"}, trend=False)
            second = await client.query("Steve", {"fromDate": "2026-12-04", "toDate": "2026-12-05", "serverId": "main"}, trend=True)

        self.assertEqual(len(clients), 1)
        self.assertTrue(clients[0].closed)
        self.assertEqual([c["json"]["method"] for c in calls], [
            "initialize",
            "notifications/initialized",
            "tools/call",
            "tools/call",
        ])
        self.assertEqual(calls[2]["headers"]["MCP-Protocol-Version"], "2025-11-25")
        self.assertEqual(calls[3]["headers"]["MCP-Protocol-Version"], "2025-11-25")
        self.assertEqual(first["servers"][0]["serverName"], "主服")
        self.assertEqual(second["servers"][0]["serverName"], "主服")

    async def test_single_query_without_context_manager_closes_client_and_signs_token(self):
        calls = []
        clients = []

        def factory(**kwargs):
            c = _FakeAsyncClient(calls, **kwargs)
            clients.append(c)
            return c

        client = ActivityClient("https://example.com/mcp/v1", self.SECRET, client_factory=factory)
        await client.query("Alex", {"fromDate": "2026-12-05", "toDate": "2026-12-05", "serverId": "all"}, trend=False)

        self.assertEqual(len(clients), 1)
        self.assertTrue(clients[0].closed)
        auth = calls[0]["headers"]["Authorization"]
        self.assertTrue(auth.startswith("Bearer "))
        payload_b64, sig_b64 = auth[len("Bearer "):].split(".", 1)
        expected_sig = base64.urlsafe_b64encode(
            hmac.new(self.SECRET.encode("utf-8"), payload_b64.encode("ascii"), hashlib.sha256).digest()
        ).decode("ascii").rstrip("=")
        self.assertEqual(sig_b64, expected_sig)
        padded = payload_b64 + "=" * (-len(payload_b64) % 4)
        claims = json.loads(base64.urlsafe_b64decode(padded).decode("utf-8"))
        self.assertEqual(claims["aud"], "player-mcp-v1")
        self.assertEqual(claims["sub"], "Alex")

    async def test_rejects_short_secret(self):
        client = ActivityClient("https://example.com/mcp/v1", "too-short")
        with self.assertRaises(ActivityError):
            await client.query("Steve", {}, trend=False)

    async def test_query_resources_and_milestones_call_expected_mcp_tools(self):
        calls = []
        client = ActivityClient("https://example.com/mcp/v1", self.SECRET, client_factory=lambda **kw: _FakeAsyncClient(calls, **kw))
        async with client:
            res = await client.query_resources("Steve", {"category": "ore", "serverId": "main"})
            miles = await client.query_milestones("Steve", {"serverId": "main"})
            details = await client.query_activity_details("Steve", {"serverId": "main", "block": "钻石矿"})

        self.assertEqual(res["servers"][0]["serverName"], "主服")
        self.assertEqual(miles["servers"][0]["serverName"], "主服")
        self.assertEqual(details["serverName"], "主服")
        tool_calls = [c["json"]["params"]["name"] for c in calls if c["json"]["method"] == "tools/call"]
        self.assertEqual(tool_calls, ["get_my_resources", "get_my_milestones", "get_my_activity_details"])


class ActivityAgentHelperTests(unittest.TestCase):
    def test_activity_arguments_normalizes_whitespace(self):
        args = activity_arguments(" 2026-12-01 ", " 2026-12-05 ", " main ", " range ")
        self.assertEqual(args, {"fromDate": "2026-12-01", "toDate": "2026-12-05", "serverId": "main"})

    def test_activity_arguments_rejects_all_with_dates(self):
        with self.assertRaises(ActivityError):
            activity_arguments("2026-12-01", "", "all", "all")

    def test_compact_activity_compresses_days(self):
        compacted = compact_activity({
            "scope": "range",
            "fromDate": "2026-12-04",
            "toDate": "2026-12-05",
            "serverDate": "2026-12-05",
            "servers": [{
                "serverName": "主服",
                "counts": {"broken": 12, "placed": 4},
                "coverage": "complete",
                "missingDates": [],
                "days": [
                    {"date": "2026-12-04", "counts": {"broken": 12, "placed": 4}},
                    {"date": "2026-12-05", "counts": None},
                ],
            }],
        })
        self.assertEqual(compacted["dayFields"], ("date", "broken", "placed"))
        self.assertEqual(compacted["servers"][0]["days"], [
            ("2026-12-04", 12, 4),
            ("2026-12-05", None, None),
        ])


if __name__ == "__main__":
    unittest.main()
