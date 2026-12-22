"""Serve one allowlisted Docker Engine operation over the management socket."""

import http.client
import ipaddress
import json
import os
import pwd
import re
import shlex
import socket
import struct
import sys
from pathlib import Path

# The installed broker runs under python -I. Only the root-owned install directory
# is added for its companion pull implementation.
sys.path.insert(0, str(Path(__file__).resolve().parent))

ENGINE_SOCKET = "/run/docker.sock"
API = "/v1.44"
MAX_REQUEST = 8192
MAX_JSON = 1024 * 1024
MAX_LOG = 24000
CONTAINER_ID = re.compile(r"[0-9a-f]{64}")
IMAGE_ID = re.compile(r"sha256:[0-9a-f]{64}")
NAME = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}")
PRIVATE_NETS = tuple(ipaddress.IPv4Network(s) for s in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))
TABS = {"containers", "images", "volumes"}


class Rejected(Exception):
    """A fixed message suitable for the console."""


class DockerConnection(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(ENGINE_SOCKET)


def engine_request(method, path, body=None, *, raw=False):
    conn = DockerConnection("localhost", timeout=12)
    try:
        payload = None if body is None else json.dumps(body, ensure_ascii=True).encode("ascii")
        conn.request(method, API + path, payload, {"Content-Type": "application/json"})
        res = conn.getresponse()
        if res.status == 304 and path.endswith("/start"):
            return None
        if res.status == 304 and "/stop?" in path:
            return None
        if not 200 <= res.status < 300:
            errors = {
                400: "Docker 拒绝了请求参数。",
                403: "Docker 拒绝执行此操作。",
                404: "对象已不存在，请刷新列表。",
                409: "对象仍在使用、名称重复或受到其他引用，请刷新后检查。",
            }
            raise Rejected(errors.get(res.status, "Docker 未能完成操作，请检查引擎、端口和可用资源。"))
        if raw:
            # Bind both bytes read and time spent even if an existing container
            # emitted a single enormous line.
            return res.read(MAX_LOG * 3 + 1)
        buf = res.read(MAX_JSON + 1)
        if len(buf) > MAX_JSON:
            raise Rejected("Docker 返回的数据过大。")
        return json.loads(buf) if buf else None
    except (OSError, http.client.HTTPException, ValueError) as exc:
        raise Rejected("无法读取 Docker 引擎响应，请检查服务状态。") from exc
    finally:
        conn.close()


def checked_id(value, kind):
    pattern = IMAGE_ID if kind == "image" else CONTAINER_ID
    if not isinstance(value, str) or not pattern.fullmatch(value):
        raise Rejected("请选择有效的本地 Docker 对象。")
    return value


def engine_summary():
    info = engine_request("GET", "/info")
    version = engine_request("GET", "/version")
    return {
        "version": info.get("ServerVersion", ""),
        "api_version": version.get("ApiVersion", ""),
        "storage_driver": info.get("Driver", ""),
        "cgroup_version": info.get("CgroupVersion", ""),
        "architecture": info.get("Architecture", ""),
        "memory_bytes": info.get("MemTotal", 0),
        "cpus": info.get("NCPU", 0),
    }


def normalized_image_id(value):
    digest = value.removeprefix("sha256:")
    return "sha256:" + digest if CONTAINER_ID.fullmatch(digest) else ""


def first_repo_tag(image):
    return next((tag for tag in image.get("RepoTags") or [] if tag and tag != "<none>:<none>"), "")


def container_row(item, tags):
    names = item.get("Names") or []
    image = item.get("Image", "")
    if ident := normalized_image_id(image):
        ident = normalized_image_id(item.get("ImageID", "")) or ident
        image = tags.get(ident) or ident[:19]
    ports = [
        {
            "ip": p.get("IP", ""),
            "host_port": p.get("PublicPort", 0),
            "container_port": p.get("PrivatePort", 0),
            "protocol": p.get("Type", ""),
        }
        for p in item.get("Ports") or []
    ]
    return {
        "id": item["Id"],
        "name": names[0].lstrip("/") if names else item["Id"][:12],
        "image": image,
        "state": item.get("State", ""),
        "status": item.get("Status", ""),
        "ports": ports,
    }


def inventory(tab):
    if tab is not None and (not isinstance(tab, str) or tab not in TABS):
        raise Rejected("Docker 列表类型无效。")
    selected = TABS if tab is None else {tab}
    result = {"engine": engine_summary()}
    if selected & {"containers", "images"}:
        rows = engine_request("GET", "/containers/json?all=1")
        images = []
        if "images" in selected:
            images = engine_request("GET", "/images/json")
        elif any(normalized_image_id(row.get("Image", "")) for row in rows):
            try:
                images = engine_request("GET", "/images/json")
            except Rejected:
                pass  # Display short IDs when the optional label lookup fails.
        if "containers" in selected:
            tags = {im["Id"]: first_repo_tag(im) for im in images}
            result["containers"] = [container_row(row, tags) for row in rows]
        if "images" in selected:
            used = {row.get("ImageID") for row in rows}
            result["images"] = [
                {
                    "id": im["Id"],
                    "tags": im.get("RepoTags") or [],
                    "size_bytes": im.get("Size", 0),
                    "created": im.get("Created", 0),
                    "in_use": im["Id"] in used,
                }
                for im in images
            ]
    if "volumes" in selected:
        vols = engine_request("GET", "/volumes")
        result["volumes"] = [
            {"name": v["Name"], "driver": v.get("Driver", "")} for v in vols.get("Volumes") or []
        ]
    return result


def sample_stats(path):
    try:
        data = engine_request("GET", path + "/stats?stream=false")
    except Rejected:
        return {"available": False}
    cpu = data.get("cpu_stats") or {}
    prev = data.get("precpu_stats") or {}
    usage = cpu.get("cpu_usage") or {}
    prev_usage = prev.get("cpu_usage") or {}
    cores = cpu.get("online_cpus") or len(usage.get("percpu_usage") or [])
    pct = None
    if cores and "system_cpu_usage" in prev and "total_usage" in prev_usage:
        sys_delta = cpu.get("system_cpu_usage", 0) - prev["system_cpu_usage"]
        delta = usage.get("total_usage", 0) - prev_usage["total_usage"]
        if sys_delta > 0 and delta >= 0:
            pct = round(100 * cores * delta / sys_delta, 2)
    mem = data.get("memory_stats") or {}
    cache = mem.get("stats") or {}
    inactive = cache.get("total_inactive_file", cache.get("inactive_file", 0))
    used = mem.get("usage", 0)
    return {
        "available": "usage" in mem,
        "memory_bytes": used - inactive if 0 <= inactive < used else used,
        "memory_limit_bytes": mem.get("limit", 0),
        "cpu_percent": pct,
        "pids": (data.get("pids_stats") or {}).get("current", 0),
    }


def inspect_detail(path):
    item = engine_request("GET", path + "/json")
    state = item["State"]
    image = item["Config"].get("Image", "")
    if ident := normalized_image_id(image):
        ident = normalized_image_id(item.get("Image", "")) or ident
        image = ident[:19]
        try:
            image = first_repo_tag(engine_request("GET", "/images/" + ident + "/json")) or image
        except Rejected:
            pass  # The container can outlive its local image tag or image record.
    ports = []
    for key, bindings in (item.get("NetworkSettings", {}).get("Ports") or {}).items():
        port, protocol = key.split("/")
        for b in bindings or [{}]:
            ports.append(
                {
                    "ip": b.get("HostIp", ""),
                    "host_port": int(b.get("HostPort") or 0),
                    "container_port": int(port),
                    "protocol": protocol,
                }
            )
    addresses = sorted({
        endpoint["IPAddress"] for endpoint in (item.get("NetworkSettings", {}).get("Networks") or {}).values()
        if isinstance(endpoint, dict) and endpoint.get("IPAddress")
    })
    return {
        "id": item["Id"],
        "name": item["Name"].lstrip("/"),
        "image": image,
        "state": state["Status"],
        "status": state["Status"],
        "ports": ports,
        "addresses": addresses,
        "health": (state.get("Health") or {}).get("Status", ""),
        "created": item.get("Created", ""),
        "started_at": state.get("StartedAt", ""),
        "finished_at": state.get("FinishedAt", ""),
        "restart_count": item.get("RestartCount", 0),
        "exit_code": state.get("ExitCode", 0),
        "memory_limit_bytes": item.get("HostConfig", {}).get("Memory", 0),
        "stats": sample_stats(path) if state.get("Running") else {"available": False},
    }


def decode_logs(data, tty):
    ceiling = MAX_LOG * 3
    clipped = len(data) > ceiling
    data = data[:ceiling]
    if not tty:
        output = bytearray()
        pos = 0
        while pos + 8 <= len(data):
            channel, length = struct.unpack_from(">B3xI", data, pos)
            if channel not in (1, 2):
                raise Rejected("日志流格式无效。")
            pos += 8
            output.extend(data[pos : pos + length])
            pos += length
        if pos != len(data) and not clipped:
            raise Rejected("日志流不完整。")
        data = bytes(output)
    # Streaming logs may contain invalid UTF-8 and control characters. Retain
    # at most 80 lines and a strict UTF-8 byte bound in the final JSON field.
    txt = data.decode("utf-8", errors="replace")
    txt = "".join(ch for ch in txt if ch in "\n\t" or ch.isprintable())
    txt = "\n".join(txt.splitlines()[-(79 if clipped else 80) :])
    if clipped:
        txt += "\n[日志已截断]"
    return txt.encode("utf-8")[-MAX_LOG:].decode("utf-8", errors="ignore")


def bind_address():
    # systemd snapshots this root-managed file using LoadCredential. Never
    # allow callers to choose the published host address or an all-interface bind.
    root = os.environ.get("CREDENTIALS_DIRECTORY")
    if root:
        try:
            lines = (Path(root) / "listen").read_text(encoding="ascii").splitlines()
            if len(lines) == 3 and {"127.0.0.1:8443", "192.168.68.1:8443"} <= set(lines):
                other = next(s for s in lines if s not in {"127.0.0.1:8443", "192.168.68.1:8443"})
                address, port = other.rsplit(":", 1)
                ip = ipaddress.IPv4Address(address)
                if port == "8443" and any(ip in net for net in PRIVATE_NETS):
                    return str(ip)
        except (OSError, ValueError, StopIteration):
            pass
    return "127.0.0.1"


def run_config(req):
    image = checked_id(req.get("id"), "image")
    name = req.get("name")
    if not isinstance(name, str) or not NAME.fullmatch(name):
        raise Rejected("容器名称须为 1–63 个字母、数字、点、下划线或短横线，且以字母或数字开头。")
    command = req.get("command", "")
    if not isinstance(command, str) or len(command) > 1024 or "\x00" in command:
        raise Rejected("启动命令格式无效或超过 1024 个字符。")
    try:
        argv = shlex.split(command)
    except ValueError as exc:
        raise Rejected("启动命令引号不匹配。") from exc
    memory, hp, cp = (req.get(k, 0) for k in ("memory_mb", "host_port", "container_port"))
    if any(type(n) is not int for n in (memory, hp, cp)):
        raise Rejected("内存和端口必须为整数。")
    memory = memory or 32
    if not 6 <= memory <= 128:
        raise Rejected("内存限制须为 6–128 MiB。")
    host = {
        "Memory": memory * 1024**2,
        "MemorySwap": memory * 1024**2,
        "PidsLimit": 64,
        "Privileged": False,
        "CapDrop": ["ALL"],
        "SecurityOpt": ["no-new-privileges"],
        "NetworkMode": "bridge",
        "LogConfig": {"Type": "json-file", "Config": {"max-size": "1m", "max-file": "2"}},
    }
    config = {"Image": image, "HostConfig": host}
    if argv:
        config["Cmd"] = argv
    if hp or cp:
        if not 1024 <= hp <= 65535 or hp in (5037, 8443, 17890) or not 1 <= cp <= 65535:
            raise Rejected("请填写有效的端口映射。宿主端口须为 1024–65535 且避开设备服务端口。")
        key = f"{cp}/tcp"
        config["ExposedPorts"] = {key: {}}
        host["PortBindings"] = {key: [{"HostIp": bind_address(), "HostPort": str(hp)}]}
    return name, config


def create_and_start(req):
    name, payload = run_config(req)
    image = engine_request("GET", "/images/" + payload["Image"] + "/json")
    if (image.get("Os"), image.get("Architecture")) != ("linux", "arm64"):
        raise Rejected("这台设备的管理台仅支持启动 linux/arm64 镜像，请选择对应架构。")
    row = engine_request("POST", "/containers/create?name=" + name, payload)
    ident = checked_id(row["Id"], "container")
    path = "/containers/" + ident
    try:
        engine_request("POST", path + "/start")
    except Rejected:
        # A disconnected response can hide a successful start. Only clean up
        # if Docker still identifies this exact container as never started.
        try:
            if engine_request("GET", path + "/json")["State"]["Status"] == "created":
                engine_request("DELETE", path + "?force=0&v=0")
        except Rejected:
            pass
        raise
    return {"created_id": ident}


def dispatch(req, incoming=None):
    if not isinstance(req, dict) or not isinstance(req.get("action"), str):
        raise Rejected("Docker 请求格式无效。")
    action = req["action"]
    allowed = {
        "list": {"tab"},
        "run": {"id", "name", "command", "host_port", "container_port", "memory_mb"},
        "pull": {"reference"},
        "load": {"size"},
        "remove-image": {"id"},
    }
    for op in ("detail", "logs", "start", "stop", "restart", "remove"):
        allowed[op] = {"id"}
    if action not in allowed or not set(req) <= allowed[action] | {"action"}:
        raise Rejected("Docker 操作或字段无效。")
    result = {}
    if action == "list":
        result = inventory(req.get("tab"))
    elif action == "pull":
        from docker_pull import pull_image

        try:
            pull_image(req.get("reference"), DockerConnection)
        except (ValueError, RuntimeError) as exc:
            raise Rejected(str(exc)) from exc
    elif action == "load":
        size = req.get("size")
        if type(size) is not int or not 0 < size <= 512 * 1024**2 or incoming is None:
            raise Rejected("请选择大小为 1 字节至 512 MiB 的镜像归档。")
        from docker_pull import load_image

        try:
            load_image(size, incoming, DockerConnection)
        except (ValueError, RuntimeError) as exc:
            raise Rejected(str(exc)) from exc
    elif action == "run":
        result = create_and_start(req)
    elif action == "remove-image":
        ident = checked_id(req.get("id"), "image")
        rows = engine_request("GET", "/containers/json?all=1")
        if any(r.get("ImageID") == ident for r in rows):
            raise Rejected("该镜像仍有关联容器。")
        engine_request("DELETE", "/images/" + ident + "?force=0&noprune=1")
    else:
        ident = checked_id(req.get("id"), "container")
        path = "/containers/" + ident
        if action == "detail":
            result["detail"] = inspect_detail(path)
        elif action == "logs":
            item = engine_request("GET", path + "/json")
            result["detail"] = {"id": item["Id"], "name": item["Name"].lstrip("/")}
            data = engine_request("GET", path + "/logs?stdout=1&stderr=1&follow=0&tail=80", raw=True)
            result["logs"] = decode_logs(data, item["Config"]["Tty"])
        elif action == "remove":
            if engine_request("GET", path + "/json")["State"]["Status"] not in ("created", "exited", "dead"):
                raise Rejected("请先停止容器，再删除。")
            engine_request("DELETE", path + "?force=0&v=0")
        else:
            endpoint = "/start" if action == "start" else "/" + action + "?t=5"
            engine_request("POST", path + endpoint)
    return {"ok": True, **result}


def unique_fields(pairs):
    data = dict(pairs)
    if len(data) != len(pairs):
        raise Rejected("Docker 请求含有重复字段。")
    return data


def main():
    with socket.socket(fileno=0) as conn:
        _, uid, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if uid != pwd.getpwnam("jz02-console").pw_uid:
            return
        # sys.stdin.buffer reads both the JSON header and any binary archive.
        # A socket-level receive timeout keeps the inherited fd blocking for
        # FileIO while preventing a stalled sender from tying up an instance.
        conn.setsockopt(socket.SOL_SOCKET, socket.SO_RCVTIMEO, struct.pack("@ll", 12, 0))
        incoming = sys.stdin.buffer
        try:
            line = incoming.readline(MAX_REQUEST + 1)
            if len(line) > MAX_REQUEST or not line.endswith(b"\n"):
                raise Rejected("Docker 请求长度或格式无效。")
            reply = dispatch(json.loads(line, object_pairs_hook=unique_fields), incoming)
        except Rejected as exc:
            reply = {"ok": False, "error": str(exc)}
        except (OSError, ValueError, KeyError, TypeError, RecursionError, ImportError, AttributeError):
            reply = {"ok": False, "error": "Docker 管理服务暂不可用。"}
        try:
            conn.settimeout(5)
            conn.sendall(json.dumps(reply, ensure_ascii=False, allow_nan=False).encode("utf-8") + b"\n")
        except OSError:
            pass


if __name__ == "__main__":
    main()
