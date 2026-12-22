#!/usr/bin/python3
"""Private, bounded access to the active Mihomo controller."""

from concurrent.futures import ThreadPoolExecutor
import fcntl
import http.client
import json
import os
from pathlib import Path
import re
import socket
import stat
import sys
import tempfile
import time
import unicodedata
from urllib.parse import quote, urlencode


CONTROLLERS = {
    "lte": Path("/run/jz02-mihomo-lte/controller.sock"),
    "lan": Path("/run/jz02-mihomo-lan/controller.sock"),
}
STATE = Path("/var/lib/jz02-proxy")
MAX_CONFIG = 2 << 20
MAX_CHOICES = 64 << 10
MAX_RESULT = 256 << 10
PROBE_TIMEOUT = 3500
PROBE_QUERY = urlencode({"url": "https://cp.cloudflare.com/generate_204",
                         "timeout": PROBE_TIMEOUT, "expected": "204"})
DELAY_LOCK = Path("/run/jz02-proxy-delay.lock")


class Rejected(Exception):
    """An operation error that may be shown in the management page."""


class LocalConnection(http.client.HTTPConnection):
    def __init__(self, path, timeout):
        super().__init__("localhost", timeout=timeout)
        self.path = path

    def connect(self):
        channel = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            channel.settimeout(self.timeout)
            channel.connect(str(self.path))
        except OSError:
            channel.close()
            raise
        self.sock = channel


def controller(mode, method, path, *, body=None, timeout=0.9):
    location = CONTROLLERS[mode]
    if not stat.S_ISSOCK(location.lstat().st_mode):
        raise OSError("Mihomo controller is unavailable")
    connection = LocalConnection(location, timeout)
    try:
        connection.request(method, path, body=body, headers={"Content-Type": "application/json"})
        with connection.getresponse() as response:
            if response.status != 200:
                return response.status, None
            encoded = response.read(MAX_RESULT + 1)
            if len(encoded) > MAX_RESULT:
                raise ValueError("controller response exceeds size limit")
            return response.status, json.loads(encoded)
    finally:
        connection.close()


def json_file(path, limit):
    with path.open("rb") as handle:
        data = handle.read(limit + 1)
    if len(data) > limit:
        raise Rejected("代理配置超过读取限制。")
    return json.loads(data)


def valid_name(name):
    return (isinstance(name, str) and 0 < len(name.encode()) <= 140
            and name == name.strip() and "," not in name
            and all(unicodedata.category(letter) != "Cc" for letter in name))


def path_segment(name):
    # Prevent exact dot-segments from being normalized before they reach Mihomo.
    return name.replace(".", "%2E") if name in (".", "..") else quote(name, safe="")


def group_path(name):
    return "/proxies/" + path_segment(name)


def inventory(path):
    config = json_file(path, MAX_CONFIG)
    groups = {group["name"]: group for group in config.get("proxy-groups", [])}
    static = {node["name"]: node["type"] for node in config.get("proxies", [])}
    providers = {}
    all_nodes = {name: (kind, "") for name, kind in static.items()}
    for provider, entry in config.get("proxy-providers", {}).items():
        members = []
        for node in entry["payload"]:
            members.append(node["name"])
            all_nodes[node["name"]] = (node["type"], provider)
        providers[provider] = members
    return groups, static, providers, all_nodes


def offline_members(group, static, providers):
    # Live Mihomo supplies the authoritative filtered membership when running.
    names = list(group.get("proxies", []))
    if group.get("include-all") or group.get("include-all-proxies"):
        names.extend(static)
    provider_names = (providers if group.get("include-all") or group.get("include-all-providers")
                      else group.get("use", []))
    for provider in provider_names:
        names.extend(providers.get(provider, ()))
    if not names and group.get("empty-fallback"):
        names.append(group["empty-fallback"])
    return list(dict.fromkeys(names))


def choices(path):
    try:
        value = json_file(path.with_name("selected.json"), MAX_CHOICES)
    except FileNotFoundError:
        return {}
    if not isinstance(value, dict) or len(value) > 97 or not all(
        valid_name(group) and valid_name(node) for group, node in value.items()
    ):
        raise Rejected("已保存的节点选择格式无效。")
    return value


def active_group(mode, name):
    status, value = controller(mode, "GET", group_path(name))
    if (status != 200 or not isinstance(value, dict) or not isinstance(value.get("all"), list)
            or len(value["all"]) > 640 or not all(valid_name(node) for node in value["all"])):
        raise Rejected("无法读取运行中的策略组。请刷新代理页面。")
    return value


def nodes(mode, path, group=None):
    result = {"ok": True, "running": False, "groups": [], "nodes": [], "selected_group": ""}
    if path is None:
        return result
    groups, static, providers, all_nodes = inventory(path)
    if group and (not valid_name(group) or group not in groups):
        raise Rejected("指定的策略组在当前配置中不存在。请刷新。")
    group = group or ("JZ02-代理" if "JZ02-代理" in groups else next(iter(groups), ""))
    selected = choices(path)
    live = None
    if mode in CONTROLLERS:
        try:
            if group:
                live = active_group(mode, group)
                result["running"] = True
            else:
                result["running"] = controller(mode, "GET", "/version")[0] == 200
        except (OSError, ValueError, http.client.HTTPException, Rejected):
            pass
    for name, entry in groups.items():
        choice = selected.get(name, entry.get("default-selected", ""))
        members = []
        if name == group:
            members = live["all"] if live else offline_members(entry, static, providers)
            if live and (now := live.get("now")) and now in members:
                choice = now
            elif not choice and entry["type"] == "select" and members:
                choice = members[0]
        result["groups"].append({"name": name, "type": entry["type"], "selected": choice, "members": members})
    result["selected_group"] = group
    result["nodes"] = [{"name": name, "type": kind} for name, (kind, _) in all_nodes.items()
                       if kind not in ("direct", "reject")]
    return result


def probe(mode, node, provider):
    path = (f"/providers/proxies/{path_segment(provider)}/{path_segment(node)}/healthcheck" if provider
            else group_path(node) + "/delay")
    try:
        status, value = controller(mode, "GET", path + "?" + PROBE_QUERY,
                                   timeout=PROBE_TIMEOUT / 1000 + 0.6)
    except TimeoutError:
        return {"name": node, "status": "timeout"}
    except (OSError, ValueError, http.client.HTTPException):
        return {"name": node, "status": "unavailable"}
    if status == 200 and isinstance(value, dict) and type(value.get("delay")) is int and 0 < value["delay"] <= 65535:
        return {"name": node, "status": "ok", "ms": value["delay"]}
    return {"name": node, "status": "timeout" if status == 504 else "unavailable"}


def delay(mode, path, names):
    if not isinstance(names, list) or not 1 <= len(names) <= 8 or not all(valid_name(name) for name in names):
        raise Rejected("每批请选择 1 至 8 个有效节点进行延迟测试。")
    if path is None or mode not in CONTROLLERS or not CONTROLLERS[mode].is_socket():
        raise Rejected("请先启用代理，再测试节点延迟。")
    _, _, _, all_nodes = inventory(path)
    if any(name not in all_nodes or all_nodes[name][0] in ("direct", "reject") for name in names):
        raise Rejected("测速列表包含当前配置之外的节点。请刷新。")
    fd = os.open(DELAY_LOCK, os.O_CREAT | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_RDWR, 0o600)
    with os.fdopen(fd, "rb+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Rejected("已有一批节点正在测速，请稍后重试。") from None
        with ThreadPoolExecutor(max_workers=3) as workers:
            futures = [workers.submit(probe, mode, name, all_nodes[name][1]) for name in dict.fromkeys(names)]
            return {"ok": True, "delays": [future.result() for future in futures]}


def put_choice(mode, group, node, timeout=0.9):
    data = json.dumps({"name": node}, ensure_ascii=False).encode()
    result, _ = controller(mode, "PUT", group_path(group), body=data, timeout=timeout)
    if result != 204:
        raise Rejected("Mihomo 拒绝了此节点。请刷新策略组后重试。")


def save_choices(path, saved):
    fd, staged = tempfile.mkstemp(prefix=".selected-", dir=path.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(saved, handle, ensure_ascii=False)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(staged, path.with_name("selected.json"))
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        Path(staged).unlink(missing_ok=True)


def select(mode, path, group, node):
    if not valid_name(group) or not valid_name(node):
        raise Rejected("请选择有效的策略组和节点。")
    if path is None or mode not in CONTROLLERS or not CONTROLLERS[mode].is_socket():
        raise Rejected("请先启用代理，再切换节点。")
    groups, _, _, _ = inventory(path)
    if group not in groups or groups[group]["type"] != "select":
        raise Rejected("仅手动选择类型的策略组可以切换节点。")
    saved = choices(path)
    try:
        current = active_group(mode, group)
        if current.get("type") != "Selector" or node not in current["all"]:
            raise Rejected("节点不在该策略组的可选列表中。")
        put_choice(mode, group, node)
    except (OSError, ValueError, http.client.HTTPException):
        raise Rejected("未收到核心确认，请刷新查看实际选中节点。") from None
    saved[group] = node
    try:
        save_choices(path, saved)
    except OSError:
        try:
            written = choices(path).get(group) == node
        except (OSError, ValueError, Rejected):
            written = False
        if not written and current.get("now") in current["all"]:
            try:
                put_choice(mode, group, current["now"])
            except (OSError, ValueError, http.client.HTTPException, Rejected):
                pass
        raise Rejected("节点选择未能确认已保存，请刷新查看实际状态。") from None
    return {"ok": True}


def restore(mode):
    target = Path(os.readlink(STATE / "active.json"))
    if (len(target.parts) != 3 or target.parts[0] != "profiles"
            or not re.fullmatch(r"[0-9a-f]{64}", target.parts[1]) or target.parts[2] != "config.json"):
        raise Rejected("代理配置索引无效。")
    path = STATE / target
    saved = choices(path)
    if not saved:
        return
    groups, _, _, _ = inventory(path)
    deadline = time.monotonic() + 6
    for group, node in saved.items():
        if group not in groups or groups[group]["type"] != "select":
            continue
        failure = "控制接口未就绪"
        while (remaining := deadline - time.monotonic()) > 0:
            try:
                current = active_group(mode, group)
                if current.get("type") == "Selector" and node in current["all"]:
                    put_choice(mode, group, node, min(remaining, 0.9))
                    break
                failure = "策略组尚未包含已保存节点"
            except Rejected:
                failure = "控制接口尚未确认策略组"
            except OSError as exc:
                failure = f"控制接口不可用（系统错误 {exc.errno}）"
            except (ValueError, http.client.HTTPException):
                failure = "控制接口返回无效响应"
            time.sleep(0.08)
        else:
            raise Rejected(failure)


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] != "restore" or sys.argv[2] not in CONTROLLERS:
        sys.exit(2)
    try:
        restore(sys.argv[2])
    except Rejected as exc:
        print(f"未能恢复已保存的策略组选项。{exc}", file=sys.stderr)
        sys.exit(1)
    except (OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as exc:
        print(f"未能读取已保存的策略组选项。{type(exc).__name__}", file=sys.stderr)
        sys.exit(1)
