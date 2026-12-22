"""Select the JZ02 radio and scope the SakuraFrp process to the selected uplink."""

import fcntl
import grp
import importlib.util
import ipaddress
import json
import pwd
import re
import socket
import struct
import subprocess
import sys
from pathlib import Path


def sibling(name):
    deployed = Path(__file__).name.startswith("jz02-")
    filename = "jz02-" + name.replace("_", "-") if deployed else name
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(filename + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


lan = sibling("proxy_lan")
relay = sibling("relay_broker")
STATE = Path("/var/lib/jz02-relay")
GUARD = STATE / "uplink"
GUARD_LOCK = STATE / ".uplink-lock"
GROUP = "jz02-frpc-egress"
CHAIN = "JZ02_FRPC_EGRESS"
CELL = "wwan0"
WIFI = "wlan0"
ENV = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C", "SYSTEMD_PAGER": "cat"}
Rejected = lan.NotReady


def command(argv, *, data=None, timeout=4):
    return subprocess.run(
        argv, input=data, capture_output=True, text=True, timeout=timeout, env=ENV, cwd="/", check=False
    )


def selected_guard():
    try:
        mode = GUARD.read_text(encoding="ascii").strip()
    except FileNotFoundError:
        return ""
    if mode not in {"lte", "lan"}:
        raise Rejected("穿透出口记录无效。")
    return mode


def attached_networks(family, mode):
    result = command(["/usr/sbin/ip", "-j", "-" + str(family), "address", "show"])
    if result.returncode:
        raise Rejected("无法读取本机接口地址。")
    bridges = command(["/usr/sbin/ip", "-j", "link", "show", "type", "bridge"])
    if bridges.returncode:
        raise Rejected("无法读取本地网桥。")
    bridge_names = {row["ifname"] for row in json.loads(bridges.stdout)}
    allowed = []
    reserved = [
        ipaddress.ip_network(n)
        for n in (
            ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16") if family == 4 else ("fc00::/7", "fe80::/10")
        )
    ]
    for iface in json.loads(result.stdout):
        dev = iface["ifname"]
        # Interface names go into iptables-restore, which also treats "+" as a wildcard.
        if dev == CELL or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,14}", dev):
            continue
        usb = bool(re.fullmatch(r"usb[0-9A-Za-z]+", dev))
        if not (usb or dev in bridge_names or (mode == "lte" and dev == WIFI)):
            continue
        for addr in iface["addr_info"]:
            subnet = ipaddress.ip_interface(f"{addr['local']}/{addr['prefixlen']}").network
            if any(subnet.version == scope.version and subnet.subnet_of(scope) for scope in reserved):
                allowed.append((dev, str(subnet)))
    return allowed


def replace_family(mode, family, gid):
    binary = "/usr/sbin/ip" + ("6" if family == 6 else "") + "tables"
    match = ["-m", "owner", "--gid-owner", str(gid), "--suppl-groups", "-j", CHAIN]
    linked = command([binary, "-w", "2", "-C", "OUTPUT", *match]).returncode == 0
    if not mode and not linked:
        return
    lines = ["*filter", f":{CHAIN} - [0:0]", f"-F {CHAIN}"]
    if mode:
        for dev in ("lo", WIFI if mode == "lan" else CELL):
            lines.append(f"-A {CHAIN} -o {dev} -j RETURN")
        for dev, cidr in attached_networks(family, mode):
            lines.append(f"-A {CHAIN} -o {dev} -d {cidr} -j RETURN")
        lines.append(f"-A {CHAIN} -j REJECT")
        if not linked:
            lines.append("-I OUTPUT 1 " + " ".join(match))
    else:
        lines.extend(["-D OUTPUT " + " ".join(match), f"-X {CHAIN}"])
    result = command([binary + "-restore", "--noflush", "-w", "2"], data="\n".join([*lines, "COMMIT", ""]))
    if result.returncode:
        raise Rejected(f"IPv{family} 穿透出口限制未生效。")


def apply_guard(mode):
    gid = grp.getgrnam(GROUP).gr_gid
    for family in (4, 6):
        replace_family(mode, family, gid)


def restore_before_start():
    with GUARD_LOCK.open("ab") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        mode = selected_guard()
        if mode:
            apply_guard(mode)


def route_to(dest):
    result = command(["/usr/sbin/ip", "-4", "-j", "route", "get", dest])
    if result.returncode:
        return {}
    rows = json.loads(result.stdout)
    return rows[0] if rows and isinstance(rows[0], dict) else {}


def lookup(host):
    try:
        return str(ipaddress.IPv4Address(host))
    except ValueError:
        pass
    try:
        result = command(["/usr/bin/getent", "ahostsv4", host], timeout=2)
    except subprocess.TimeoutExpired:
        return ""
    if result.returncode or not result.stdout.split():
        return ""
    return str(ipaddress.IPv4Address(result.stdout.split()[0]))


def node_for_status():
    # Limit to this service invocation. Older logs or a stopped client do not establish its endpoint.
    state = command(["/usr/bin/systemctl", "show", "jz02-frpc.service", "-p", "ActiveState", "-p", "InvocationID"])
    fields = dict(line.split("=", 1) for line in state.stdout.splitlines() if "=" in line)
    invocation = fields.get("InvocationID", "")
    if fields.get("ActiveState") == "active" and re.fullmatch(r"[a-f0-9]{32}", invocation):
        log = command(["/usr/bin/journalctl", "--no-pager", "--quiet", "--lines=120", "--output=cat",
                       "_SYSTEMD_INVOCATION_ID=" + invocation])
        for line in reversed(log.stdout.splitlines()):
            match = re.search(r"正在连接节点\s*\[([A-Za-z0-9.-]{1,253}),", line)
            if match and relay.valid_host(match[1]):
                return match[1], "frpc"
    try:
        host = relay.read_config().get("node_host", "")
    except (OSError, ValueError, relay.Rejected):
        host = ""
    return host, "gateway" if host else ""


def report():
    saved = lan.parse_profile(lan.optional_file(lan.PROFILE, 8192))
    active_ids = lan.active_wifi()
    active = ""
    if saved and saved["id"] in active_ids:
        active = "lan"
    elif lan.originals()["WIFI"] in active_ids:
        active = "lte"
    default = route_to("1.1.1.1")
    iface = default.get("dev", "")
    # Report the system's real selected resolver(s), including a local stub if configured.
    dns = []
    for line in Path("/etc/resolv.conf").read_text().splitlines():
        words = line.split()
        if len(words) >= 2 and words[0] == "nameserver":
            try:
                dns.append(str(ipaddress.ip_address(words[1])))
            except ValueError:
                pass
    host, node_source = node_for_status()
    ip = lookup(host) if host else ""
    node_route = route_to(ip) if ip else {}
    guard = selected_guard()
    desired = guard or lan.selected_mode()
    sta_ip = ""
    if active == "lan":
        addresses = lan.net.ip_json("address", "show", "dev", WIFI, "scope", "global")
        sta_ip = next(
            (a["local"] for row in addresses for a in row["addr_info"] if a["family"] == "inet"), ""
        )
    intended = WIFI if desired == "lan" else CELL
    notice = ""
    if active != desired or iface != intended:
        notice = "实际无线状态或默认出口与所选方式不一致。"
    if host and (not ip or node_route.get("dev") != intended):
        notice += "节点 IPv4 尚未解析或系统到该地址的路由不经所选接口。"
    return {
        "mode": desired,
        "guard_mode": guard,
        "active_mode": active,
        "interface": WIFI if active == "lan" else CELL if active == "lte" and iface == CELL else "",
        "ip": sta_ip if active == "lan" else default.get("prefsrc", ""),
        "ssid": saved["ssid"] if active == "lan" else "",
        "saved_ssid": saved["ssid"] if saved else "",
        "default_interface": iface,
        "dns": dns,
        "node_host": host,
        "node_source": node_source,
        "node_ip": ip,
        "node_interface": node_route.get("dev", ""),
        "proxy_enabled": lan.ENABLED.is_file(),
        "notice": notice,
    }


def switch(req):
    mode = req["mode"]
    if mode not in ("lte", "lan") or any(
        not isinstance(req.get(f, ""), str) for f in ("ssid", "wifi_password")
    ):
        raise Rejected("上网方式或 Wi-Fi 参数无效。")
    with lan.lock(lan.BROKER_LOCK) as held:
        if not held:
            raise Rejected("网络设置正在更新，请稍后再试。")
        current = lan.selected_mode()
        saved = lan.parse_profile(lan.optional_file(lan.PROFILE, 8192))
        if mode == "lan":
            ssid, password = lan.credentials(req, saved)
        else:
            ssid, password = "", None
        active_proxy = lan.ENABLED.is_file() or any(
            lan.service_status(s) in {"active", "activating"} for s in (lan.CORE, lan.net.CORE)
        )
        same_station = bool(saved and saved["ssid"] == ssid and password is None)
        if active_proxy and (mode != current or (mode == "lan" and not same_station)):
            raise Rejected("网络代理正在使用当前无线模式。请先在网络代理中停用代理，再切换上网方式。")
        with GUARD_LOCK.open("ab") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            old = selected_guard()
            try:
                # Record the new strict policy before moving the radio. An interruption cannot
                # restart frpc on the unselected network, even if the radio transaction rolls back.
                lan.replace(GUARD, (mode + "\n").encode("ascii"))
                apply_guard(mode)
                if not active_proxy:
                    lan.change_mode(
                        {"mode": mode, "ssid": ssid, "wifi_password": password or ""},
                        require_uplink=False,
                        # Refresh downstream subnets *inside* the radio rollback transaction.
                        after_activation=(lambda: apply_guard(mode)) if mode == "lte" else None,
                    )
            except Exception:
                apply_guard(old)
                lan.replace(GUARD, (old + "\n").encode("ascii") if old else None)
                raise


def dispatch(req):
    if not isinstance(req, dict):
        raise Rejected("上网方式请求无效。")
    if req == {"action": "link_status"}:
        return {"ok": True, "link": report()}
    if (
        req.get("action") == "link_switch"
        and "mode" in req
        and set(req) <= {"action", "mode", "ssid", "wifi_password"}
    ):
        switch(req)
        return {"ok": True, "link": report()}
    raise Rejected("上网方式操作无效。")


def main():
    if sys.argv[1:] == ["guard"]:
        restore_before_start()
        return
    with socket.socket(fileno=0) as conn:
        _, uid, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if uid != pwd.getpwnam("jz02-console").pw_uid:
            return
        conn.settimeout(5)
        try:
            with conn.makefile("rb") as reader:
                line = reader.readline(4097)
            if len(line) > 4096 or not line.endswith(b"\n"):
                raise Rejected("上网方式请求长度无效。")
            reply = dispatch(json.loads(line, object_pairs_hook=relay.unique))
        except Rejected as exc:
            reply = {"ok": False, "error": str(exc)}
        except (OSError, ValueError, KeyError, TypeError, relay.Rejected, subprocess.SubprocessError):
            reply = {"ok": False, "error": "无法完整读取或设置上网方式，请从 USB 管理入口刷新。"}
        conn.sendall(json.dumps(reply, ensure_ascii=False).encode("utf-8") + b"\n")


if __name__ == "__main__":
    main()
