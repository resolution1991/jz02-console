#!/usr/bin/python3
"""Select the managed Wi-Fi station and restrict its explicit proxy to that LAN."""

import base64
import configparser
import fcntl
import grp
import importlib.util
import ipaddress
import json
import os
import pwd
import re
import socket
import stat
import struct
import sys
import tempfile
import time
import uuid
from contextlib import contextmanager
from pathlib import Path


def shared_network():
    filename = "jz02-proxy-network.py" if Path(__file__).name.startswith("jz02-") else "proxy_network.py"
    spec = importlib.util.spec_from_file_location("jz02_proxy_network", Path(__file__).with_name(filename))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


net = shared_network()
NotReady = net.NotReady
STATE = Path("/var/lib/jz02-proxy")
MODE = STATE / "mode.json"
ENABLED = STATE / "enabled"
TRANSACTION = STATE / ".lan-transaction"
BROKER_LOCK = STATE / ".lock"
RADIO_LOCK = Path("/run/jz02-config.lock")
AP_TRANSACTION = Path("/etc/jz02-console/.wifi-transaction")
ORIGINAL_FLAGS = Path("/run/jz02-proxy-wifi-autoconnect.json")
PROFILE = Path("/etc/NetworkManager/system-connections/JZ02-PROXY-LAN.nmconnection")
PROFILE_NAME = "JZ02-PROXY-LAN"
RUNTIME = Path("/run/jz02-proxy-lan")
RUNTIME_LOCK = Path("/run/jz02-proxy-lan.lock")
CORE = "jz02-mihomo-lan.service"
PORT = 17890
IN_CHAIN = "JZ02_PROXY_LAN_IN"
TAG = ["-m", "comment", "--comment", "jz02-proxy-lan"]
USB = ipaddress.IPv4Network("192.168.68.0/24")
ACTIVATE_WAIT = "22"


def read_file(path, limit, *, mask=0o077):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as handle:
        meta = os.fstat(handle.fileno())
        if meta.st_uid != 0 or not stat.S_ISREG(meta.st_mode) or meta.st_mode & mask:
            raise NotReady("旁路模式文件权限无效。")
        body = handle.read(limit + 1)
    if len(body) > limit:
        raise NotReady("旁路模式文件大小无效。")
    return body


def optional_file(path, limit):
    try:
        return read_file(path, limit)
    except FileNotFoundError:
        return None


def sync_dir(path):
    fd = os.open(path, os.O_DIRECTORY | os.O_CLOEXEC | os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def replace(path, data, group=None):
    if data is None:
        path.unlink(missing_ok=True)
        sync_dir(path.parent)
        return
    fd, name = tempfile.mkstemp(prefix=".jz02-lan-", dir=path.parent)
    staged = Path(name)
    try:
        with os.fdopen(fd, "wb") as handle:
            if group is not None:
                os.fchown(handle.fileno(), 0, group)
                os.fchmod(handle.fileno(), 0o640)
            handle.write(data)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(staged, path)
        sync_dir(path.parent)
    finally:
        staged.unlink(missing_ok=True)


def save_json(path, data, group=None):
    # Mihomo parses JSON as YAML. Write UTF-8 to preserve non-BMP node
    # names, which the YAML parser rejects as JSON surrogate escapes.
    replace(path, json.dumps(data, ensure_ascii=False).encode("utf-8"), group)


@contextmanager
def lock(path):
    fd = os.open(path, os.O_CREAT | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_RDWR, 0o600)
    with os.fdopen(fd, "rb+") as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            yield False
        else:
            yield True


def mode_from(body):
    if body is None:
        return "lte"
    value = json.loads(body)
    if not isinstance(value, dict) or value.get("mode") not in ("lte", "lan"):
        raise NotReady("代理网络模式记录无效。")
    return value["mode"]


def selected_mode():
    return mode_from(optional_file(MODE, 256))


def parse_profile(body):
    if body is None:
        return None
    cfg = configparser.ConfigParser(interpolation=None)
    cfg.read_string(body.decode("utf-8"))
    connection, wireless = cfg["connection"], cfg["wifi"]
    if connection.get("id") != PROFILE_NAME or connection.get("interface-name") != "wlan0":
        raise NotReady("已保存的旁路 Wi-Fi 配置无效。")
    if wireless.get("mode") != "infrastructure":
        raise NotReady("已保存的旁路 Wi-Fi 配置模式无效。")
    ssid = bytes(int(byte) for byte in wireless["ssid"].rstrip(";").split(";")).decode("utf-8")
    return {"id": str(uuid.UUID(connection["uuid"])), "ssid": ssid,
            "auto": connection.getboolean("autoconnect")}


def credentials(payload, saved):
    ssid, password = payload.get("ssid", ""), payload.get("wifi_password", "")
    if not isinstance(ssid, str) or not isinstance(password, str):
        raise NotReady("Wi-Fi 名称或密码格式无效。")
    ssid = ssid or (saved["ssid"] if saved else "")
    encoded = ssid.encode("utf-8")
    if not 1 <= len(encoded) <= 32 or re.search(r"[\x00-\x1f\x7f-\x9f]", ssid):
        raise NotReady("Wi-Fi 名称须为 1 至 32 个 UTF-8 字节。")
    if password == "":
        if saved and ssid == saved["ssid"]:
            return ssid, None
        raise NotReady("首次连接新 Wi-Fi 需要输入密码。")
    passphrase = 8 <= len(password) <= 63 and password.isascii() and password.isprintable()
    if not passphrase and not re.fullmatch(r"[0-9a-fA-F]{64}", password):
        raise NotReady("Wi-Fi 密码须为 8 至 63 个可打印 ASCII 字符，或 64 位十六进制密钥。")
    return ssid, password


def keyfile(ident, ssid, password):
    # NetworkManager's keyfile format accepts a semicolon-delimited byte array
    # for the SSID. GKeyFile uses escapes for literal backslashes and spaces.
    ssid_bytes = "".join(f"{byte};" for byte in ssid.encode("utf-8"))
    secret = password.replace("\\", "\\\\").replace(" ", "\\s")
    return f"""[connection]
id={PROFILE_NAME}
uuid={ident}
type=wifi
interface-name=wlan0
autoconnect=true
autoconnect-priority=999
autoconnect-retries=0

[wifi]
mode=infrastructure
ssid={ssid_bytes}

[wifi-security]
key-mgmt=wpa-psk
psk-flags=0
psk={secret}

[ipv4]
method=auto
route-metric=40
may-fail=false
ignore-auto-dns=false
never-default=false

[ipv6]
method=disabled
""".encode()


def nm(*args, timeout=4, check=True):
    return net.call((net.NMCLI, *args), timeout=timeout, check=check)


def originals():
    result = {}
    for line in nm("-t", "-f", "NAME,UUID,TYPE", "connection", "show").stdout.splitlines():
        fields = line.rsplit(":", 2)
        if len(fields) != 3 or fields[0] not in ("WIFI", "4G-WIFI") or fields[2] != "802-11-wireless":
            continue
        name, ident, _ = fields
        if name in result:
            raise NotReady("设备 Wi-Fi 配置名称重复，无法安全切换。")
        result[name] = str(uuid.UUID(ident))
    if "WIFI" not in result:
        raise NotReady("找不到设备原有的 WIFI 热点配置。")
    return result


def original_auto(ident):
    flag = nm("-g", "connection.autoconnect", "connection", "show", "uuid", ident).stdout.strip()
    if flag not in ("yes", "no"):
        raise NotReady("无法读取原 Wi-Fi 配置的自动连接状态。")
    return flag


def read_original_flags():
    body = optional_file(ORIGINAL_FLAGS, 1024)
    return json.loads(body) if body is not None else {}


def suppress_originals(profiles):
    flags = read_original_flags()
    for ident in profiles.values():
        if ident not in flags:
            flags[ident] = original_auto(ident)
    save_json(ORIGINAL_FLAGS, flags)
    for ident in profiles.values():
        if original_auto(ident) != "no":
            nm("connection", "modify", "--temporary", "uuid", ident, "connection.autoconnect", "no")


def restore_originals(profiles):
    flags = read_original_flags()
    for ident in profiles.values():
        flag = flags.get(ident)
        if flag in ("yes", "no") and original_auto(ident) != flag:
            nm("connection", "modify", "--temporary", "uuid", ident, "connection.autoconnect", flag)
    ORIGINAL_FLAGS.unlink(missing_ok=True)


def active_wifi(*, settled=True):
    rows = nm("-t", "-f", "UUID,DEVICE,STATE", "connection", "show", "--active").stdout.splitlines()
    return {parts[0] for row in rows if len(parts := row.split(":")) == 3 and parts[1] == "wlan0"
            and (parts[2] == "activated" or not settled)}


def disable_saved(body):
    if body is not None and parse_profile(body)["auto"]:
        changed = re.sub(rb"(?m)^autoconnect=true$", b"autoconnect=false", body, count=1)
        if changed == body:
            raise NotReady("保存的旁路 Wi-Fi 配置需重新输入密码。")
        replace(PROFILE, changed)
        nm("--wait", "3", "connection", "load", str(PROFILE))


def activate(ident, message):
    try:
        result = nm("--wait", ACTIVATE_WAIT, "connection", "up", "uuid", ident, "ifname", "wlan0",
                    timeout=int(ACTIVATE_WAIT) + 2, check=False)
    except NotReady:
        raise NotReady(message) from None
    if result.returncode:
        raise NotReady(message)


def lan_scope(address):
    return any(address.network.subnet_of(scope) for scope in net.SCOPE) and not address.network.overlaps(USB)


def station(saved):
    result = {"wlan": False, "wan": False, "ready": False, "lan_ip": "", "lan_prefix": 0,
              "lan_ssid": "", "saved_ssid": saved["ssid"] if saved else "",
              "proxy_port": PORT, "dns": []}
    if not saved or saved["id"] not in active_wifi():
        return result
    result.update(wlan=True, lan_ssid=saved["ssid"])
    addresses = [
        ipaddress.IPv4Interface(f"{item['local']}/{item['prefixlen']}")
        for device in net.ip_json("address", "show", "dev", "wlan0", "scope", "global")
        for item in device.get("addr_info", [])
        if "UP" in device.get("flags", []) and item.get("family") == "inet"
        and not item.get("secondary") and "secondary" not in item.get("flags", [])
    ]
    if len(addresses) != 1 or not lan_scope(addresses[0]):
        return result
    address = addresses[0]
    result.update(lan_ip=str(address.ip), lan_prefix=address.network.prefixlen)
    if not any(row.get("dev") == "wlan0" and row.get("gateway")
               for row in net.ip_json("route", "show", "default")):
        return result
    routes = net.call((net.IP, "-N", "-j", "-4", "route", "get", "1.1.1.1"), timeout=3, check=False)
    if routes.returncode or not any(item.get("dev") == "wlan0" and item.get("prefsrc", item.get("src")) == str(address.ip)
                                    for item in json.loads(routes.stdout)):
        return result
    result["wan"] = True
    dns = []
    for line in nm("-g", "IP4.DNS", "device", "show", "wlan0").stdout.splitlines():
        try:
            server = ipaddress.IPv4Address(line)
        except ValueError:
            continue
        if not (server.is_loopback or server.is_unspecified or server.is_multicast or server == address.ip):
            lookup = net.call((net.IP, "-N", "-j", "-4", "route", "get", str(server)), timeout=3, check=False)
            if lookup.returncode == 0 and any(row.get("dev") == "wlan0" for row in json.loads(lookup.stdout)):
                dns.append(str(server))
        if len(dns) == 3:
            break
    result.update(ready=bool(dns), dns=dns)
    return result


def use_station(saved, profiles, *, require_uplink=True, recovering=False):
    if not saved or not saved["auto"]:
        raise NotReady("找不到可自动重连的旁路 Wi-Fi 配置。")
    suppress_originals(profiles)
    deadline = time.monotonic() + int(ACTIVATE_WAIT) + 5
    current = station(saved)
    if not current["wlan"] and saved["id"] not in active_wifi(settled=False):
        nm("device", "set", "wlan0", "autoconnect", "yes")
        try:
            activate(saved["id"], "旁路 Wi-Fi 连接超时或认证失败。请检查名称、密码和信号。")
        except NotReady:
            if not recovering:
                raise
            # Reloading a profile can race NM's own automatic activation. Observe
            # the original association and lease before declaring rollback failed.
        current = station(saved)
    while not (current["ready"] if require_uplink else current["lan_ip"]) and time.monotonic() < deadline:
        time.sleep(0.35)
        current = station(saved)
    if not current["lan_ip"]:
        raise NotReady("旁路 Wi-Fi 未取得可用内网 IPv4 地址，或网段与 USB 管理冲突。")
    if require_uplink and not current["ready"]:
        raise NotReady("旁路 Wi-Fi 未取得主默认路由或可用 DNS。")
    return current


def check_dns(current):
    for server in current["dns"]:
        ident = os.urandom(2)
        query = ident + b"\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01"
        try:
            with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as probe:
                probe.settimeout(1)
                probe.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, b"wlan0\x00")
                probe.bind((current["lan_ip"], 0))
                probe.connect((server, 53))
                probe.send(query)
                reply = probe.recv(512)
        except OSError:
            continue
        if len(reply) >= 12 and reply[:2] == ident:
            flags, _, answers = struct.unpack_from("!HHH", reply, 2)
            if flags & 0x800F == 0x8000 and answers:
                return
    raise NotReady("旁路 Wi-Fi 的 DHCP DNS 未能解析域名，请检查上游网络。")


def use_hotspot(body, profiles):
    disable_saved(body)
    restore_originals(profiles)
    if not net.network_status()["wlan"]:
        nm("device", "set", "wlan0", "autoconnect", "yes")
        activate(profiles["WIFI"], "无法恢复原有 Wi-Fi 热点。")
    if not net.network_status()["wlan"]:
        raise NotReady("原有 Wi-Fi 热点未就绪。")


def replay():
    journal = json.loads(read_file(TRANSACTION, 24576))
    old_mode = base64.b64decode(journal["mode"], validate=True) if journal["mode"] is not None else None
    old_profile = base64.b64decode(journal["profile"], validate=True) if journal["profile"] is not None else None
    mode = mode_from(old_mode)
    saved = parse_profile(old_profile)
    replace(PROFILE, old_profile)
    replace(MODE, old_mode)
    # reload also removes a just-created profile when the rollback removed its keyfile
    nm("--wait", "3", "connection", "reload")
    profiles = originals()
    if mode == "lan":
        use_station(saved, profiles, require_uplink=False, recovering=True)
    else:
        use_hotspot(old_profile, profiles)
    replace(TRANSACTION, None)


def change_mode(payload, *, require_uplink=True, after_activation=None):
    new_mode = payload.get("mode")
    if new_mode not in ("lan", "lte"):
        raise NotReady("网络模式无效。")
    with lock(RADIO_LOCK) as held:
        if not held or AP_TRANSACTION.exists():
            raise NotReady("热点配置正在更新或等待恢复，稍后重试网络模式切换。")
        if TRANSACTION.exists():
            replay()
        old_mode = optional_file(MODE, 256)
        old_profile = optional_file(PROFILE, 8192)
        mode_from(old_mode)
        saved = parse_profile(old_profile)
        profiles = originals()
        new_body = old_profile
        if new_mode == "lan":
            ssid, password = credentials(payload, saved)
            if password is not None:
                # A fresh UUID forces a new association even when only the PSK changed.
                new_body = keyfile(str(uuid.uuid4()), ssid, password)
            elif not saved["auto"]:
                new_body = old_profile.replace(b"\nautoconnect=false\n", b"\nautoconnect=true\n", 1)
        journal = {
            "mode": base64.b64encode(old_mode).decode("ascii") if old_mode is not None else None,
            "profile": base64.b64encode(old_profile).decode("ascii") if old_profile is not None else None,
        }
        save_json(TRANSACTION, journal)
        try:
            if new_mode == "lan":
                if new_body != old_profile:
                    # Reload removes the old UUID before NetworkManager loads its replacement.
                    replace(PROFILE, new_body)
                    nm("--wait", "3", "connection", "reload")
                current = use_station(parse_profile(new_body), profiles, require_uplink=require_uplink)
                if require_uplink:
                    check_dns(current)
            else:
                use_hotspot(old_profile, profiles)
            if after_activation is not None:
                after_activation()
            save_json(MODE, {"mode": new_mode})
            replace(TRANSACTION, None)
        except (OSError, ValueError, KeyError, TypeError, configparser.Error, NotReady):
            try:
                replay()
            except NotReady as err:
                raise NotReady(f"切换失败，原 Wi-Fi 仍在恢复：{err} 可通过 USB 查看当前状态。") from None
            except (OSError, ValueError, KeyError, TypeError, configparser.Error):
                raise NotReady("切换失败，原 Wi-Fi 恢复尚未完成。可通过 USB 查看当前状态。") from None
            raise


def ipt(*args):
    return net.ipt("filter", *args)


def firewall_rules():
    return net.table_rules("filter")


def has_tag(rule):
    return any(rule[index:index + len(TAG)] == TAG for index in range(len(rule)))


def owned_hooks(rules):
    return [rule for rule in rules if rule[:2] in (["-A", "INPUT"], ["-A", "OUTPUT"]) and has_tag(rule)]


def check_guard_space():
    if "legacy" not in net.command(net.IPTABLES, "--version"):
        raise NotReady("旁路代理需要与设备防火墙一致的 iptables legacy 后端。")
    rules = net.table_rules("filter", load=True)
    if ["-N", IN_CHAIN] in rules or owned_hooks(rules):
        raise NotReady("旁路代理所需防火墙链已被占用。")


def setup_guard(current, uid):
    interface = ipaddress.IPv4Interface(f"{current['lan_ip']}/{current['lan_prefix']}")
    ipt("-I", "OUTPUT", "1", "-m", "owner", "--uid-owner", str(uid),
        "!", "-o", "wlan0", *TAG, "-j", "REJECT")
    ipt("-N", IN_CHAIN)
    ipt("-A", IN_CHAIN, "-i", "wlan0", "-s", str(interface.network),
        "-d", str(interface.ip), *TAG, "-j", "ACCEPT")
    ipt("-A", IN_CHAIN, *TAG, "-j", "DROP")
    ipt("-I", "INPUT", "1", "-p", "tcp", "--dport", str(PORT), *TAG, "-j", IN_CHAIN)


def clear_guard():
    rules = firewall_rules()
    for rule in owned_hooks(rules):
        ipt("-D", *rule[1:])
    if ["-N", IN_CHAIN] not in rules:
        return
    members = [rule for rule in rules if rule[:2] == ["-A", IN_CHAIN]]
    if any(not has_tag(rule) for rule in members):
        raise NotReady("旁路代理防火墙链包含外部规则。")
    for rule in members:
        ipt("-D", *rule[1:])
    ipt("-X", IN_CHAIN)


def core_config(current):
    pointer = Path(os.readlink(STATE / "active.json"))
    if (len(pointer.parts) != 3 or pointer.parts[0] != "profiles" or
            not re.fullmatch(r"[0-9a-f]{64}", pointer.parts[1]) or pointer.parts[2] != "config.json"):
        raise NotReady("代理配置索引无效。")
    config = json.loads(read_file(STATE / pointer, 4 * 1024 * 1024, mask=0o037))
    for field in ("port", "socks-port", "mixed-port", "redir-port", "tproxy-port"):
        config.pop(field, None)
    config["interface-name"] = "wlan0"
    config["allow-lan"] = True
    config["listeners"] = [{"name": "jz02-lan-mixed", "type": "mixed", "listen": current["lan_ip"],
                            "port": PORT, "udp": False}]
    server = current["dns"]
    config["dns"] = {
        "enable": True, "ipv6": False, "enhanced-mode": "redir-host",
        "default-nameserver": server, "nameserver": server, "proxy-server-nameserver": server,
        "direct-nameserver": server,
    }
    return config


def state_for(current):
    return {key: current[key] for key in ("lan_ip", "lan_prefix", "dns")}


def runtime_state():
    raw = optional_file(RUNTIME / "state.json", 2048)
    return json.loads(raw) if raw is not None else None


def detach():
    if not RUNTIME.is_dir():
        return
    clear_guard()
    for name in ("config.json", "state.json"):
        (RUNTIME / name).unlink(missing_ok=True)
    RUNTIME.rmdir()


def current_station():
    return station(parse_profile(optional_file(PROFILE, 8192)))


def ready_station():
    if not ENABLED.is_file() or selected_mode() != "lan" or TRANSACTION.exists():
        return None
    current = current_station()
    return current if current["ready"] else None


def prepare():
    detach()
    current = ready_station()
    if current is None:
        raise NotReady("旁路 Wi-Fi 上游未就绪。")
    if any(net.local_port(row) == str(PORT) for row in net.listeners()):
        raise NotReady("旁路代理端口已被占用。")
    check_guard_space()
    uid = pwd.getpwnam("jz02-proxy").pw_uid
    gid = grp.getgrnam("jz02-proxy").gr_gid
    config = core_config(current)
    RUNTIME.mkdir(mode=0o750)
    try:
        os.chown(RUNTIME, 0, gid)
        RUNTIME.chmod(0o750)
        save_json(RUNTIME / "config.json", config, gid)
        save_json(RUNTIME / "state.json", {**state_for(current), "verified": False})
        setup_guard(current, uid)
    except (NotReady, OSError):
        detach()
        raise


def guard_attached():
    rules = firewall_rules()
    hooks = owned_hooks(rules)
    return (any(rule[:2] == ["-A", "INPUT"] for rule in hooks) and
            any(rule[:2] == ["-A", "OUTPUT"] for rule in hooks) and
            sum(rule[:2] == ["-A", IN_CHAIN] and has_tag(rule) for rule in rules) == 2)


def attach():
    state = runtime_state()
    current = ready_station()
    if not current or not state or state_for(current) != {key: state.get(key) for key in state_for(current)}:
        raise NotReady("旁路代理启动过程中 Wi-Fi 地址或 DNS 已变化。")
    endpoint = f"{current['lan_ip']}:{PORT}"
    pid = net.command(net.SYSTEMCTL, "show", CORE, "-p", "MainPID", "--value").strip()
    if not pid.isdigit() or pid == "0":
        raise NotReady("旁路代理核心尚未启动。")
    deadline = time.monotonic() + 4
    while time.monotonic() < deadline:
        listeners = [row for row in net.listeners() if net.local_port(row) == str(PORT)]
        if (len(listeners) == 1 and len(listeners[0]) == 7 and listeners[0][0] == "tcp"
                and listeners[0][4] == endpoint and f"pid={pid}," in listeners[0][6]):
            if not guard_attached():
                raise NotReady("旁路代理防火墙保护未生效。")
            save_json(RUNTIME / "state.json", {**state_for(current), "verified": True})
            return
        time.sleep(0.15)
    raise NotReady("旁路代理未按预期监听 Wi-Fi 地址。")


def status():
    saved = parse_profile(optional_file(PROFILE, 8192))
    mode = selected_mode()
    if mode != "lan":
        saved_ssid = saved["ssid"] if saved else ""
        return {**station(None), "saved_ssid": saved_ssid, "attached": False}
    try:
        current = station(saved)
        state = runtime_state()
        current["ready"] = current["ready"] and not TRANSACTION.exists()
        current["attached"] = bool(current["ready"] and state and state.pop("verified", False) and
                                   state_for(current) == state and guard_attached())
        return current
    except (NotReady, OSError, KeyError, TypeError, ValueError):
        return {**station(None), "saved_ssid": saved["ssid"] if saved else "", "attached": False}


def queue(action, unit):
    net.command(net.SYSTEMCTL, "--no-block", action, unit)


def service_status(unit):
    return net.command(net.SYSTEMCTL, "show", unit, "-p", "ActiveState", "--value").strip()


def stopping(unit):
    if service_status(unit) not in ("inactive", "failed", "deactivating"):
        queue("stop", unit)


def reconcile_station():
    stopping(net.CORE)
    report = status()
    if not report["ready"] or not ENABLED.is_file():
        stopping(CORE)
    saved = parse_profile(optional_file(PROFILE, 8192))
    if not saved or not saved["auto"]:
        return
    if not report["ready"] or not ORIGINAL_FLAGS.exists():
        use_station(saved, originals(), require_uplink=ENABLED.is_file())
        report = status()
    if not ENABLED.is_file() or not report["ready"]:
        return
    process = service_status(CORE)
    if process == "active" and not report["attached"]:
        queue("restart", CORE)
    elif process in ("inactive", "failed"):
        queue("start", CORE)


def reconcile():
    with lock(BROKER_LOCK) as broker_held:
        if not broker_held:
            return
        with lock(RADIO_LOCK) as radio_held:
            if not radio_held:
                return
            if TRANSACTION.exists():
                stopping(CORE)
                stopping(net.CORE)
                if AP_TRANSACTION.exists():
                    return
                replay()
            if selected_mode() == "lan":
                reconcile_station()
            else:
                stopping(CORE)
                net.reconcile()


def main():
    if len(sys.argv) != 2 or os.geteuid() != 0:
        return 2
    action = sys.argv[1]
    try:
        if action == "switch":
            payload = json.loads(sys.stdin.buffer.read(4097))
            if not isinstance(payload, dict):
                raise NotReady("网络模式参数无效。")
            change_mode(payload)
            print('{"ok":true}')
        elif action == "status":
            value = status()
            value.pop("dns", None)
            print(json.dumps(value, ensure_ascii=False))
        elif action == "ready":
            return 0 if ready_station() else 1
        elif action == "reconcile":
            reconcile()
        elif action in ("prepare", "attach", "detach"):
            with lock(RUNTIME_LOCK) as held:
                if not held:
                    raise NotReady("旁路代理网络操作进行中。")
                {"prepare": prepare, "attach": attach, "detach": detach}[action]()
        else:
            return 2
    except (OSError, ValueError, KeyError, TypeError, configparser.Error, NotReady) as error:
        message = str(error) if isinstance(error, NotReady) else "旁路模式的系统配置或运行记录无效。"
        if action == "switch":
            print(json.dumps({"ok": False, "error": message}, ensure_ascii=False))
            return 0
        print(message, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
