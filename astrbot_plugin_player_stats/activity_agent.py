"""Helpers for formatting and validating player activity MCP payloads."""

import json

from .activity_client import ActivityError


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
    from_date = (from_date or "").strip()
    to_date = (to_date or "").strip()
    server_id = (server_id or "all").strip()
    scope = (scope or "").strip()
    if scope not in ("", "range", "all"):
        raise ActivityError("范围请选择当天、日期区间或全部历史。")
    if scope == "all" and (from_date or to_date):
        raise ActivityError("全部历史查询无需指定日期。")
    arguments = {"fromDate": from_date, "toDate": to_date, "serverId": server_id}
    if scope == "all":
        arguments["scope"] = scope
    return arguments
