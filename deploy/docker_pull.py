"""Bounded transfers between the device Docker Engine and its image sources."""

import errno
import http.client
import json
import os
import re
import signal
import socket
import tarfile
import time
from contextlib import contextmanager
from urllib.parse import urlencode

API = "/v1.44/images/"
MIB = 1024 * 1024
MAX_ARCHIVE = 512 * MIB
RESERVE = 64 * MIB
COMPONENT = r"[a-z0-9]+(?:(?:[.]|_{1,2}|-+)[a-z0-9]+)*"
REFERENCE = re.compile(
    rf"(?P<name>{COMPONENT}(?:/{COMPONENT})*)"
    r"(?::(?P<tag>[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?"
    r"(?:@(?P<digest>sha256:[0-9a-f]{64}))?"
)


def pull_parameters(reference):
    if not isinstance(reference, str) or len(reference) > 256:
        raise ValueError("请填写有效的 Docker Hub 公共镜像名。")
    reference = reference.removeprefix("docker.io/")
    match = REFERENCE.fullmatch(reference)
    if not match:
        raise ValueError("镜像名格式无效，请使用 仓库/镜像:标签 或 @sha256 摘要。")
    name = match["name"]
    namespace = name.split("/", 1)[0]
    if "/" in name and ("." in namespace or namespace == "localhost"):
        raise ValueError("在线拉取支持 Docker Hub 公共镜像，其他来源可导入 TAR。")
    if "/" not in name:
        name = "library/" + name
    return {
        "fromImage": "docker.io/" + name,
        "tag": match["digest"] or match["tag"] or "latest",
        "platform": "linux/arm64",
    }


def check_storage(incoming=0):
    stat = os.statvfs("/")
    if stat.f_bavail * stat.f_frsize < RESERVE + incoming * 2:
        raise ValueError("设备可用空间不足，需为镜像展开和系统运行预留空间。")


@contextmanager
def transfer(connection_class):
    # Each systemd request is a separate process. A single abstract UNIX socket
    # serializes imports and pulls without leaving a filesystem lock behind.
    guard = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    conn = connection_class("localhost", timeout=120)

    def expire(_sig, _frame):
        raise TimeoutError()

    old_handler = signal.getsignal(signal.SIGALRM)
    try:
        try:
            guard.bind(b"\x00jz02-console-docker-image-transfer")
        except OSError as exc:
            if exc.errno == errno.EADDRINUSE:
                raise ValueError("已有镜像正在传输，请稍后再试。") from exc
            raise
        signal.signal(signal.SIGALRM, expire)
        signal.setitimer(signal.ITIMER_REAL, 120)
        yield conn
    except TimeoutError as exc:
        raise RuntimeError("镜像传输超时，请检查网络并刷新镜像列表。") from exc
    except (OSError, http.client.HTTPException) as exc:
        raise RuntimeError("镜像传输中断，请检查 Docker 引擎并刷新镜像列表。") from exc
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, old_handler)
        conn.close()
        guard.close()


def transfer_error(message):
    message = str(message).lower()
    cases = (
        (("no space",), "设备可用空间不足。"),
        (
            ("ratelimit", "toomanyrequests", "rate limit"),
            "Docker Hub 的匿名拉取已达到限额。",
        ),
        (
            ("unauthorized", "denied", "manifest unknown", "not found"),
            "镜像或标签不存在，或仓库需要登录。",
        ),
        (("no matching manifest",), "该镜像缺少 Linux ARM64 版本。"),
        (
            (
                "timeout",
                "deadline",
                "dial tcp",
                "proxyconnect",
                "no such host",
                "tls handshake",
            ),
            "设备无法连接镜像仓库，请检查网络或导入 TAR。",
        ),
    )
    for fragments, hint in cases:
        if any(f in message for f in fragments):
            return RuntimeError(hint)
    return RuntimeError("Docker 未能接收镜像，请核对镜像来源、文件格式和设备空间。")


def read_result(response, importing):
    if response.status != 200:
        raise transfer_error(response.read(4096).decode("utf-8", "replace"))
    complete = False
    next_check = time.monotonic() + 2
    while True:
        line = response.readline(16385)
        if not line:
            break
        if len(line) > 16384:
            raise RuntimeError("Docker 传输回执过长，请刷新镜像列表。")
        try:
            event = json.loads(line)
            if not isinstance(event, dict):
                raise TypeError("invalid Docker transfer event")
        except (UnicodeError, TypeError, ValueError) as exc:
            raise RuntimeError("Docker 返回了无效的传输回执。") from exc
        if event.get("error") or event.get("errorDetail"):
            raise transfer_error(event.get("error") or event["errorDetail"])
        if importing:
            complete |= str(event.get("stream", "")).startswith("Loaded image")
        else:
            complete |= str(event.get("status", "")).startswith("Status:")
        if time.monotonic() >= next_check:
            check_storage()
            next_check = time.monotonic() + 2
    if not complete:
        raise RuntimeError("未收到镜像完成回执，请刷新本地镜像列表确认。")


def pull_image(reference, connection_class):
    query = urlencode(pull_parameters(reference))
    check_storage()
    with transfer(connection_class) as conn:
        conn.request("POST", API + "create?" + query, body=b"")
        read_result(conn.getresponse(), importing=False)


def load_image(size, incoming, connection_class):
    if type(size) is not int or not 1024 <= size <= MAX_ARCHIVE:
        raise ValueError("请选择不超过 512 MiB 的未压缩 docker save TAR 文件。")
    check_storage(size)
    with transfer(connection_class) as conn:
        header = incoming.read(512)
        try:
            tarfile.TarInfo.frombuf(header, "utf-8", "surrogateescape")
        except tarfile.HeaderError as exc:
            raise ValueError(
                "文件不是有效的未压缩 TAR，请使用 docker save 导出的镜像。"
            ) from exc
        conn.putrequest("POST", API + "load?quiet=1")
        conn.putheader("Content-Type", "application/x-tar")
        conn.putheader("Content-Length", str(size))
        conn.endheaders()
        conn.send(header)
        remaining = size - len(header)
        while remaining:
            block = incoming.read(min(65536, remaining))
            if not block:
                raise ValueError("上传未完成，请重新选择镜像文件。")
            conn.send(block)
            remaining -= len(block)
        read_result(conn.getresponse(), importing=True)
