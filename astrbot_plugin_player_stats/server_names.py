"""Canonical server names used in AstrBot replies and reports."""

SERVER_NAMES = {"main": "主服", "sub": "生电服"}


def server_label(server_id: str | None, fallback: str = "") -> str:
    return SERVER_NAMES.get(server_id) or fallback or server_id or ""
