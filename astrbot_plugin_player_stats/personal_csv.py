"""Private AstrBot entry points for ownership and CSV delivery."""

import asyncio
import hashlib
import json
from pathlib import Path
from tempfile import TemporaryDirectory

from astrbot.api.event import MessageChain
from astrbot.api.message_components import File

from .activity_client import ActivityError


class PersonalCSV:
    def __init__(self):
        self.tasks: set[asyncio.Task] = set()

    async def close(self):
        for task in self.tasks:
            task.cancel()
        await asyncio.gather(*self.tasks, return_exceptions=True)

    @staticmethod
    def actor(event) -> str:
        platform = event.unified_msg_origin.split(":", 1)[0]
        sender = str(event.get_sender_id() or "").strip()
        if not platform or not sender:
            raise ActivityError("无法确认当前 QQ 用户。")
        return hashlib.sha256(json.dumps([platform, sender]).encode("utf-8")).hexdigest()

    @staticmethod
    def dates(server_id, start="", end="", days=30):
        params = {"serverId": server_id}
        if start:
            params["fromDate"] = start
        if end:
            params["toDate"] = end
        if not start:
            params["days"] = days
        return params

    @staticmethod
    def coverage(result):
        notices = []
        missing = result.get("missingDates") or []
        if missing:
            notices.append(f"缺少 {len(missing)} 天日志")
        if result.get("failedFiles"):
            notices.append(f'{result["failedFiles"]} 份文件未完整读取')
        return "，".join(notices)

    async def start(self, event, client, player, actor, params):
        job = await client.call(player, "start_my_export", params, actor=actor)
        task = asyncio.create_task(self._wait_and_send(event, client, player, actor, job["id"]))
        self.tasks.add(task)
        task.add_done_callback(self.tasks.discard)
        return f'已开始导出。完成后私聊发送 CSV，也可用 /领取明细 {job["id"]} 查看。'

    async def _wait_and_send(self, event, client, player, actor, job_id):
        try:
            deadline = asyncio.get_running_loop().time() + 210
            while True:
                if asyncio.get_running_loop().time() >= deadline:
                    raise TimeoutError
                await asyncio.sleep(4)
                result = await client.call(player, "get_my_export", {"id": job_id}, actor=actor)
                if result["state"] != "running":
                    break
            await self.send_result(event, client, player, actor, result)
        except (TimeoutError, ActivityError):
            await event.send(event.plain_result(f"可用 /领取明细 {job_id} 查看导出结果。"))
        except Exception:
            # Manual retrieval remains available if a platform send fails.
            return

    async def send_result(self, event, client, player, actor, result):
        if result["state"] == "running":
            await event.send(event.plain_result("导出仍在进行。"))
            return
        if result["state"] != "ready":
            await event.send(event.plain_result(result.get("message") or "导出未完成。"))
            return
        with TemporaryDirectory(prefix="player-events-") as directory:
            attachment = Path(directory) / "my-player-events.csv"
            await client.download(player, actor, result["id"], attachment)
            await event.send(MessageChain(chain=[File(name=attachment.name, file=str(attachment))]))
        suffix = self.coverage(result)
        await event.send(event.plain_result(f'已发送 {result["rows"]} 条操作记录' + (f"。{suffix}。" if suffix else "。")))
