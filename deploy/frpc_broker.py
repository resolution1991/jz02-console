"""Socket-activated, allowlisted management of the local SakuraFrp client."""

import fcntl
import json
import os
from pathlib import Path
import pwd
import re
import socket
import struct
import subprocess
import tempfile


STATE = Path("/var/lib/jz02-frpc-config")
CONFIG = STATE / "client.env"
UNIT = "jz02-frpc.service"
VERSION = Path("/usr/local/libexec/jz02-frpc.version")
TOKEN = re.compile(r"[A-Za-z0-9]{16,128}")
TUNNELS = re.compile(r"[1-9][0-9]{0,9}(?:,[1-9][0-9]{0,9}){0,31}")
CONTROLS = {"start", "stop", "restart", "enable", "disable"}


class Rejected(Exception):
    """Only fixed, safe messages may be returned to the console."""


def read_config():
    try:
        text = CONFIG.read_text(encoding="ascii")
    except FileNotFoundError:
        return "", ""
    lines = text.splitlines()
    if len(lines) == 2:
        token = lines[0].removeprefix("NATFRP_TOKEN=")
        ids = lines[1].removeprefix("NATFRP_TARGET=")
        if (lines[0].startswith("NATFRP_TOKEN=") and lines[1].startswith("NATFRP_TARGET=")
                and TOKEN.fullmatch(token) and TUNNELS.fullmatch(ids)):
            return token, ids
    raise Rejected("设备上的隧道配置格式无效。")


def save_config(token, ids):
    if active_state() not in {"inactive", "failed"}:
        raise Rejected("请先停止隧道，再保存配置。")
    if not token:
        token, _ = read_config()
    if not isinstance(token, str) or not TOKEN.fullmatch(token):
        raise Rejected("请输入有效的 SakuraFrp 访问密钥。")
    if not isinstance(ids, str) or not TUNNELS.fullmatch(ids):
        raise Rejected("请输入 1 至 32 个有效的隧道 ID，以英文逗号分隔。")
    if len(set(ids.split(","))) != len(ids.split(",")):
        raise Rejected("隧道 ID 不能重复。")
    with tempfile.NamedTemporaryFile(mode="w", encoding="ascii", dir=STATE, delete=False) as handle:
        try:
            handle.write(f"NATFRP_TOKEN={token}\nNATFRP_TARGET={ids}\n")
            handle.flush()
            os.fsync(handle.fileno())
            os.replace(handle.name, CONFIG)
            fd = os.open(STATE, os.O_DIRECTORY)
            try:
                os.fsync(fd)
            finally:
                os.close(fd)
        finally:
            Path(handle.name).unlink(missing_ok=True)


def systemctl(*args):
    return subprocess.run(
        ["/usr/bin/systemctl", *args, UNIT], capture_output=True,
        timeout=15, env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"},
    )


def active_state():
    result = systemctl("show", "--property=ActiveState", "--value")
    if result.returncode:
        raise Rejected("无法读取隧道进程状态。")
    return result.stdout.decode("ascii").strip()


def boot_enabled():
    result = systemctl("is-enabled")
    value = result.stdout.decode("ascii").strip()
    if value not in {"enabled", "disabled", "enabled-runtime", "masked", "masked-runtime"}:
        raise Rejected("无法读取隧道自启状态。")
    return value == "enabled"


def control(action):
    args = [action]
    if action in {"enable", "disable"}:
        args.append("--no-reload")
    if systemctl(*args).returncode:
        raise Rejected("服务操作失败，请查看隧道日志。")


def client_version():
    return VERSION.read_text(encoding="utf-8").strip()


def read_logs(token):
    result = subprocess.run(
        ["/usr/bin/journalctl", "--unit=" + UNIT, "--no-pager", "--quiet",
         "--output=short-iso", "--lines=60"],
        capture_output=True, timeout=5,
    )
    if result.returncode:
        raise Rejected("暂时无法读取隧道日志。")
    text = result.stdout.decode("utf-8", errors="replace")
    if token:
        text = text.replace(token, "[redacted]")
    return text.encode("utf-8")[-24000:].decode("utf-8", errors="replace")


def dispatch(request):
    if not isinstance(request, dict) or not isinstance(request.get("action"), str):
        raise Rejected("隧道请求格式无效。")
    action = request["action"]
    if action not in CONTROLS | {"status", "logs", "save", "clear"}:
        raise Rejected("未知的隧道操作。")
    fields = {"action", "token", "tunnel_ids"} if action == "save" else {"action"}
    if not request.keys() <= fields or (action == "save" and "tunnel_ids" not in request):
        raise Rejected("隧道请求字段无效。")
    with (STATE / ".lock").open("ab") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if action == "save":
            if not isinstance(request.get("token", ""), str):
                raise Rejected("访问密钥格式无效。")
            save_config(request.get("token", ""), request["tunnel_ids"])
        elif action == "clear":
            if active_state() not in {"inactive", "failed"} or boot_enabled():
                raise Rejected("请先停止隧道并关闭开机自启，再清除配置。")
            CONFIG.unlink(missing_ok=True)
        token, ids = read_config()
        if action in CONTROLS:
            if not token and action in {"start", "restart", "enable"}:
                raise Rejected("请先保存访问密钥和隧道 ID。")
            control(action)
        reply = {"ok": True, "configured": bool(token), "tunnel_ids": ids,
                 "active": active_state(), "enabled": boot_enabled(), "version": client_version()}
        if action == "logs":
            reply["logs"] = read_logs(token)
        return reply


def unique_fields(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise Rejected("隧道请求含有重复字段。")
    return obj


def main():
    with socket.socket(fileno=0) as conn:
        _, uid, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if uid != pwd.getpwnam("jz02-console").pw_uid:
            return
        conn.settimeout(5)
        try:
            with conn.makefile("rb") as incoming:
                line = incoming.readline(4097)
            if len(line) > 4096 or not line.endswith(b"\n"):
                raise Rejected("隧道请求长度或格式无效。")
            reply = dispatch(json.loads(line, object_pairs_hook=unique_fields))
        except Rejected as exc:
            reply = {"ok": False, "error": str(exc)}
        except (OSError, ValueError, RecursionError, subprocess.SubprocessError):
            reply = {"ok": False, "error": "设备上的隧道服务暂不可用。"}
        try:
            conn.sendall(json.dumps(reply, ensure_ascii=False).encode("utf-8") + b"\n")
        except OSError:
            pass


if __name__ == "__main__":
    main()
