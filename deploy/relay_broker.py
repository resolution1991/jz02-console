"""Manage a dedicated forwarding-only sshd without changing the system SSH service."""

import base64
import configparser
import fcntl
import hashlib
import importlib.util
import ipaddress
import json
import os
from pathlib import Path
import pwd
import re
import socket
import struct
import stat
import subprocess
import sys
import tempfile
import time
import uuid


STATE = Path("/var/lib/jz02-relay")
UNIT = "jz02-relay.service"
HEADER = "# JZ02 relay settings "
TARGET_NETS = tuple(map(ipaddress.ip_network, ("127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))
LABEL = re.compile(r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?")
ACTIONS = {"status", "save", "clear", "start", "stop", "enable", "disable"}


LAN_UNIT = "jz02-relay-lan.service"
SAVED_WIFI = Path("/etc/NetworkManager/system-connections/JZ02-PROXY-LAN.nmconnection")
RADIO_TRANSACTION = Path("/var/lib/jz02-proxy/.lan-transaction")
LAN_ACTIONS = {"lan_save", "lan_clear", "lan_start", "lan_stop", "lan_enable", "lan_disable"}
ACTIONS |= LAN_ACTIONS | {"routes_save"}
lan_file = Path(__file__).with_name("relay_lan.py")
if not lan_file.exists():
    lan_file = Path(__file__).with_name("jz02-relay-lan.py")
lan_spec = importlib.util.spec_from_file_location("relay_lan", lan_file)
lan_forward = importlib.util.module_from_spec(lan_spec)
lan_spec.loader.exec_module(lan_forward)


class Rejected(Exception):
    pass


def valid_port(port):
    return type(port) is int and 1 <= port <= 65535


def valid_host(host):
    if not isinstance(host, str) or not 1 <= len(host) <= 253:
        return False
    if re.fullmatch(r"[0-9.]+", host):
        try:
            return str(ipaddress.IPv4Address(host)) == host
        except ValueError:
            return False
    return all(LABEL.fullmatch(part) for part in host.split("."))


def clean_key(key):
    if not isinstance(key, str) or len(key) > 512 or not key.isprintable():
        raise Rejected("请输入网关的 OpenSSH Ed25519 公钥。")
    parts = key.split(" ", 2)
    if len(parts) < 2 or parts[0] != "ssh-ed25519" or not re.fullmatch("[A-Za-z0-9+/]{68}", parts[1]):
        raise Rejected("公钥类型或格式有误。")
    blob = base64.b64decode(parts[1], validate=True)
    if not blob.startswith(b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20") or len(blob) != 51:
        raise Rejected("公钥内容有误。")
    return " ".join(parts[:2])


def validate_config(conf):
    if not isinstance(conf, dict) or set(conf) != {"gateway_host", "node_host", "node_port", "public_key", "routes"}:
        raise Rejected("转发配置字段无效。")
    if not valid_host(conf["gateway_host"]) or not valid_host(conf["node_host"]) or not valid_port(conf["node_port"]):
        raise Rejected("请检查公网入口、Sakura 节点和节点端口。")
    validate_routes(conf["routes"])
    return {**conf, "public_key": clean_key(conf["public_key"])}


def validate_routes(routes):
    if not isinstance(routes, list) or not 1 <= len(routes) <= 32:
        raise Rejected("请设置 1 至 32 条 TCP 转发规则。")
    seen_ports = set()
    for item in routes:
        if not isinstance(item, dict) or set(item) != {"name", "public_port", "target_ip", "target_port"}:
            raise Rejected("转发规则字段无效。")
        name = item["name"]
        if not isinstance(name, str) or not 1 <= len(name) <= 48 or name.strip() != name or not name.isprintable():
            raise Rejected("名称应为 1 至 48 个可见字符。")
        if not (valid_port(item["public_port"]) and valid_port(item["target_port"])):
            raise Rejected("端口应为 1 至 65535 的整数。")
        if item["public_port"] in seen_ports:
            raise Rejected("公网监听端口不能重复。")
        seen_ports.add(item["public_port"])
        try:
            ip = ipaddress.IPv4Address(item["target_ip"])
        except (ValueError, TypeError):
            raise Rejected("目的地址应为内网或环回 IPv4 地址。") from None
        if str(ip) != item["target_ip"] or not any(ip in net for net in TARGET_NETS):
            raise Rejected("目的地址应为内网或环回 IPv4 地址。")
    return routes


def encoded(conf):
    return json.dumps(conf, sort_keys=True, ensure_ascii=True, separators=(",", ":"))


def revision(conf):
    return hashlib.sha256(encoded(conf).encode()).hexdigest() if conf else ""


def sshd_config(conf):
    conf = validate_config(conf)
    targets = sorted({f'{r["target_ip"]}:{r["target_port"]}' for r in conf["routes"]})
    return f"""{HEADER}{encoded(conf)}
AddressFamily inet
ListenAddress 127.0.0.1
Port 17443
HostKey {STATE}/host_ed25519
PidFile none
AllowUsers jz02-relay
AuthenticationMethods publickey
PubkeyAuthentication yes
PubkeyAcceptedAlgorithms ssh-ed25519
AuthorizedKeysFile none
AuthorizedKeysCommand /usr/bin/echo restrict,port-forwarding {conf["public_key"]}
AuthorizedKeysCommandUser nobody
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
UsePAM no
MaxSessions 0
PermitTTY no
X11Forwarding no
AllowAgentForwarding no
PermitTunnel no
PermitUserRC no
PermitUserEnvironment no
AllowStreamLocalForwarding no
AllowTcpForwarding local
GatewayPorts no
PermitListen none
PermitOpen {" ".join(targets)}
ClientAliveInterval 30
ClientAliveCountMax 3
LoginGraceTime 20
MaxStartups 4:50:8
"""


def systemctl(*args, check=True, unit=UNIT):
    p = subprocess.run(["/usr/bin/systemctl", *args, unit], capture_output=True, timeout=22)
    if check and p.returncode:
        raise Rejected("端口转发系统服务操作失败。请检查本地 17443 端口及服务日志。")
    return p.stdout.decode("ascii").strip()


def active_state(unit=UNIT):
    return systemctl("show", "--property=ActiveState", "--value", unit=unit)


def enabled(unit=UNIT):
    st = systemctl("is-enabled", check=False, unit=unit)
    if st not in {"enabled", "disabled"}:
        raise Rejected("无法读取端口转发服务自启状态。")
    return st == "enabled"


def config_path():
    return STATE / "current" / "sshd_config"


def read_config():
    try:
        with config_path().open(encoding="ascii") as handle:
            line = handle.readline()
    except FileNotFoundError:
        return {}
    if not line.startswith(HEADER):
        raise Rejected("设备上的端口转发配置格式有误。")
    return validate_config(json.loads(line[len(HEADER):]))


def dirsync():
    fd = os.open(config_path().parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def stage(conf):
    with tempfile.NamedTemporaryFile(mode="w", encoding="ascii", dir=config_path().parent, delete=False) as h:
        path = Path(h.name)
        try:
            h.write(sshd_config(conf))
            h.flush()
            os.fsync(h.fileno())
            p = subprocess.run(["/usr/sbin/sshd", "-t", "-f", str(path)], capture_output=True, timeout=5)
            if p.returncode:
                raise Rejected("设备 OpenSSH 未通过转发配置检查。")
        except BaseException:
            path.unlink(missing_ok=True)
            raise
    return path


def route_bindings(routes):
    return {(r["public_port"], r["target_ip"], r["target_port"]) for r in routes}


def install_config(conf, old):
    if conf == old:
        return
    staged = stage(conf)
    backup = None
    path = config_path()
    try:
        if old:
            backup = staged.with_suffix(".bak")
            os.link(path, backup)
        def access(c):
            return (c.get("public_key"), route_bindings(c.get("routes", [])))
        running = access(old) != access(conf) and active_state() not in {"inactive", "failed"}
        if running:
            systemctl("stop")
        try:
            os.replace(staged, path)
            dirsync()
            if running:
                systemctl("start")
        except (Rejected, OSError, subprocess.SubprocessError):
            if running:
                systemctl("stop")
            if backup:
                os.replace(backup, path)
            else:
                path.unlink(missing_ok=True)
            dirsync()
            if running and old:
                systemctl("start")
            raise
    finally:
        staged.unlink(missing_ok=True)
        if backup:
            backup.unlink(missing_ok=True)


def public_host_key():
    return clean_key((STATE / "host_ed25519.pub").read_text(encoding="ascii").strip())


def lan_path():
    return config_path().with_name("lan.json")


def read_lan():
    try:
        return json.loads(lan_path().read_text(encoding="ascii"))
    except FileNotFoundError:
        return {"pin": "", "routes": []}


def write_lan(policy):
    if not policy["routes"] and not policy["pin"]:
        lan_path().unlink(missing_ok=True)
    else:
        with tempfile.NamedTemporaryFile(mode="w", dir=lan_path().parent, delete=False) as h:
            tmp = Path(h.name)
            try:
                h.write(encoded(policy))
                h.flush()
                os.fsync(h.fileno())
                os.replace(tmp, lan_path())
            finally:
                tmp.unlink(missing_ok=True)
    dirsync()


def shared(old_edge, policy):
    return old_edge.get("routes", policy["routes"])


def edge_revision(edge, routes):
    return revision(edge or ({"routes": routes} if routes else {}))


def authorization_matches_profile(pin):
    if not pin:
        return None
    try:
        if RADIO_TRANSACTION.exists():
            return None
        expected = uuid.UUID(pin)
        fd = os.open(SAVED_WIFI, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(fd, encoding="utf-8") as handle:
            info = os.fstat(fd)
            if (info.st_uid != 0 or not stat.S_ISREG(info.st_mode)
                    or info.st_mode & 0o077 or info.st_size > 8192):
                return None
            # The managed keyfile writes these two public sections before Wi-Fi credentials.
            metadata = []
            for line in handle:
                if line.startswith("[") and line.strip() not in {"[connection]", "[wifi]"}:
                    break
                metadata.append(line)
        cfg = configparser.ConfigParser(interpolation=None)
        cfg.read_string("".join(metadata))
        connection = cfg["connection"]
        if (connection["id"] != lan_forward.PROFILE or connection["type"] != "wifi"
                or connection["interface-name"] != lan_forward.IFACE or cfg["wifi"]["mode"] != "infrastructure"):
            return None
        match = uuid.UUID(connection["uuid"]) == expected
        return None if RADIO_TRANSACTION.exists() else match
    except (OSError, ValueError, KeyError, TypeError, configparser.Error):
        return None


def lan_status(routes, policy):
    state = active_state(LAN_UNIT)
    info = {"address": "", "detail": "", "phase": "stopped"}
    if state == "active":
        try:
            fd = os.open(lan_forward.RUN / "status.json", os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW)
            with os.fdopen(fd, "rb") as h:
                reported = json.loads(h.read(2048))
            if reported["phase"] not in {"listening", "waiting", "error"}:
                raise ValueError("invalid LAN status")
            info = {k: str(reported.get(k, ""))[:160] for k in info}
        except (OSError, KeyError, ValueError, TypeError):
            info.update(phase="waiting", detail="正在检查已授权的 Wi-Fi。")
    elif state in {"failed", "activating"}:
        info.update(phase="error" if state == "failed" else "waiting", detail="局域网转发进程正在恢复。")
    match = authorization_matches_profile(policy["pin"])
    if match is not None:
        info["authorization_matches_profile"] = match
    return {**info, "active": state, "enabled": enabled(LAN_UNIT), "routes": routes,
            "revision": revision(routes), "authorized": bool(policy["pin"])}


def update_shared(old, edge, policy, routes):
    previous = shared(old, policy)
    changed = route_bindings(previous) != route_bindings(routes)
    had_lan = active_state(LAN_UNIT) not in {"inactive", "failed"} if changed else False
    if changed and (had_lan or enabled(LAN_UNIT)):
        check_lan_routes(routes, policy["pin"])
    if had_lan:
        systemctl("stop", unit=LAN_UNIT)
    touched_edge = False
    try:
        if policy["routes"] != routes:
            write_lan({**policy, "routes": routes})
        if edge != old:
            install_config(edge, old)
            touched_edge = True
        if had_lan:
            systemctl("start", unit=LAN_UNIT)
    except (Rejected, OSError, subprocess.SubprocessError):
        if touched_edge:
            if old:
                install_config(old, edge)
            else:
                config_path().unlink(missing_ok=True)
                dirsync()
        write_lan(policy)
        if had_lan:
            systemctl("start", unit=LAN_UNIT)
        raise


def check_lan_routes(routes, pin=""):
    ips = {"127.0.0.1", "192.168.68.1"}
    listen_ip = ""
    if pin:
        try:
            station = lan_forward.station(pin)
        except (OSError, ValueError, subprocess.SubprocessError):
            station = None
        if station:
            listen_ip = str(station[0].ip)
            ips.update(station[1])
    # The forwarding process verifies its current address again before binding.
    error = lan_forward.policy_error(routes, ips, listen_ip)
    if error:
        raise Rejected(error + "，请修改这条映射。")


def control_lan(action, policy, routes):
    if action in {"lan_stop", "lan_disable"}:
        args = ["stop"] if action == "lan_stop" else ["disable", "--no-reload"]
        systemctl(*args, unit=LAN_UNIT)
        return
    if not routes:
        raise Rejected("请先保存服务规则。")
    try:
        pin = lan_forward.approved_uuid()
    except (OSError, ValueError, subprocess.SubprocessError):
        pin = ""
    check_lan_routes(routes, pin)
    if not pin:
        raise Rejected("请先选择并保存局域网入口要使用的 Wi-Fi。")
    rebind = pin != policy["pin"] and active_state(LAN_UNIT) not in {"inactive", "failed"}
    if rebind:
        systemctl("stop", unit=LAN_UNIT)
    write_lan({"routes": routes, "pin": pin})
    if action == "lan_enable":
        systemctl("enable", "--no-reload", unit=LAN_UNIT)
    if action == "lan_start" or rebind:
        systemctl("start", unit=LAN_UNIT)


def dispatch(req):
    if not isinstance(req, dict) or not isinstance(req.get("action"), str) or req["action"] not in ACTIONS:
        raise Rejected("未知的端口转发操作。")
    action = req["action"]
    fields = {"action"}
    if action in {"save", "clear", "lan_save", "lan_clear", "routes_save"}:
        fields.add("expected_revision")
    if action == "save":
        fields.add("config")
    if action in {"lan_save", "routes_save"}:
        if action == "routes_save" and req.get("confirm_empty") is True:
            fields.add("confirm_empty")
            if "routes" in req:
                fields.add("routes")
        else:
            fields.add("routes")
    if set(req) != fields:
        raise Rejected("端口转发请求字段无效。")
    with (STATE / ".lock").open("ab") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        conf = read_config()
        policy = read_lan()
        routes = shared(conf, policy)
        rev = revision(routes) if action in LAN_ACTIONS or action == "routes_save" else edge_revision(conf, routes)
        if "expected_revision" in req and req["expected_revision"] != rev:
            raise Rejected("配置已变化，请刷新页面后再保存。")
        if action == "save":
            new = validate_config(req["config"])
            update_shared(conf, new, policy, new["routes"])
        elif action in {"routes_save", "lan_save"}:
            if req.get("confirm_empty") is True:
                if (req.get("routes", []) != [] or len(routes) != 1 or conf
                        or enabled(LAN_UNIT) or active_state(LAN_UNIT) not in {"inactive", "failed"}):
                    raise Rejected("仅在未配置公网网关、局域网服务已停止且自启关闭时，可删除最后一条映射。")
                write_lan({**policy, "routes": []})
            else:
                new_routes = validate_routes(req["routes"])
                if action == "lan_save":
                    check_lan_routes(new_routes)
                new = {**conf, "routes": new_routes} if conf else {}
                update_shared(conf, new, policy, new_routes)
        elif action == "clear":
            if policy["routes"] != routes:
                write_lan({**policy, "routes": routes})
            systemctl("stop")
            systemctl("disable", "--no-reload")
            config_path().unlink(missing_ok=True)
            dirsync()
        elif action == "lan_clear":
            systemctl("stop", unit=LAN_UNIT)
            systemctl("disable", "--no-reload", unit=LAN_UNIT)
            write_lan({"pin": "", "routes": routes if conf else []})
        elif action in LAN_ACTIONS:
            control_lan(action, policy, routes)
        elif action in {"start", "enable", "stop", "disable"}:
            if action in {"start", "enable"} and not conf:
                raise Rejected("请先保存公网网关公钥和转发规则。")
            if action in {"enable", "disable"}:
                systemctl(action, "--no-reload")
            else:
                systemctl(action)
        conf = read_config()
        policy = read_lan()
        routes = shared(conf, policy)
        return {"ok": True, "config": conf, "configured": bool(conf), "host_key": public_host_key(),
                "active": active_state(), "enabled": enabled(), "revision": edge_revision(conf, routes),
                "lan": lan_status(routes, policy)}


def unique(pairs):
    data = dict(pairs)
    if len(data) != len(pairs):
        raise Rejected("请求含有重复字段。")
    return data


def serve():
    with socket.socket(fileno=0) as conn:
        _, uid, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if uid != pwd.getpwnam("jz02-console").pw_uid:
            return
        conn.settimeout(5)
        try:
            with conn.makefile("rb") as incoming:
                line = incoming.readline(32769)
            if len(line) > 32768 or not line.endswith(b"\n"):
                raise Rejected("请求格式或长度无效。")
            reply = dispatch(json.loads(line, object_pairs_hook=unique))
        except Rejected as exc:
            reply = {"ok": False, "error": str(exc)}
        except (OSError, ValueError, TypeError, KeyError, RecursionError, subprocess.SubprocessError):
            reply = {"ok": False, "error": "设备上的端口转发服务暂不可用。"}
        try:
            conn.sendall(json.dumps(reply, ensure_ascii=False).encode() + b"\n")
        except OSError:
            pass


def ready():
    expected = public_host_key()
    for _ in range(5):
        p = subprocess.run(["/usr/bin/ssh-keyscan", "-T", "1", "-p", "17443", "-t", "ed25519", "127.0.0.1"],
                           capture_output=True, timeout=3)
        if any(row.partition(" ")[2] == expected for row in p.stdout.decode("ascii").splitlines()):
            return 0
        time.sleep(0.2)
    return 1


if __name__ == "__main__":
    if sys.argv[1:] == ["ready"]:
        sys.exit(ready())
    serve()
