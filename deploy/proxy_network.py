#!/usr/bin/python3
"""Own only the runtime IPv4 hooks for JZ02V10's Wi-Fi proxy."""

from contextlib import contextmanager
import fcntl
import ipaddress
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import time

IP = "/usr/sbin/ip"
IPTABLES = "/usr/sbin/iptables"
NMCLI = "/usr/bin/nmcli"
SS = "/usr/bin/ss"
SYSTEMCTL = "/usr/bin/systemctl"
STATE = Path("/run/jz02-proxy-network.json")
LOCK = "/run/jz02-proxy-network.lock"
ENABLED = Path("/var/lib/jz02-proxy/enabled")
MODE = Path("/var/lib/jz02-proxy/mode.json")
RADIO_TRANSACTION = Path("/var/lib/jz02-proxy/.lan-transaction")
CORE = "jz02-mihomo.service"
PROXY_PORT = "17895"
DNS_PORT = "15353"
MARK_VALUE = 0x00800000
MARK = "0x800000/0x800000"
TABLE = "245"
PREFERENCE = "12405"
ROUTE_PROTOCOL = "245"
TAG = "jz02-proxy"
TAG_ARGS = ["-m", "comment", "--comment", TAG]
ENV = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C", "SYSTEMD_PAGER": "cat"}

CHAINS = {"filter": "JZ02_PROXY_IN", "mangle": "JZ02_PROXY_PRE", "nat": "JZ02_PROXY_DNS"}
SCOPE = tuple(ipaddress.IPv4Network(net) for net in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))
BYPASS = ("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
          "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4")


class NotReady(Exception):
    """A bounded user-visible failure without command output."""


def call(args, *, timeout=5, check=True):
    try:
        result = subprocess.run(args, capture_output=True, text=True, timeout=timeout, env=ENV, cwd="/")
    except (OSError, subprocess.SubprocessError):
        raise NotReady("系统网络命令不可用或超时。") from None
    if check and result.returncode:
        raise NotReady("系统网络命令执行失败。")
    return result


def command(*args):
    return call(args).stdout


def lte_selected():
    if RADIO_TRANSACTION.exists():
        return False
    try:
        with MODE.open("rb") as handle:
            return json.loads(handle.read(256)).get("mode") == "lte"
    except FileNotFoundError:
        return True
    except (OSError, AttributeError, TypeError, ValueError):
        return False


def ip_json(*args):
    return json.loads(command(IP, "-N", "-j", "-4", *args))


def ipt(table, *args, check=True):
    return call((IPTABLES, "-w", "2", "-t", table, *args), check=check)


def table_rules(table, *, load=False):
    if not load:
        try:
            if table not in Path("/proc/net/ip_tables_names").read_text().splitlines():
                return []
        except FileNotFoundError:
            return []
    return [shlex.split(line) for line in ipt(table, "-S").stdout.splitlines()]


def read_state():
    try:
        with STATE.open("r") as source:
            value = json.load(source)
    except FileNotFoundError:
        return None
    gateway = ipaddress.IPv4Address(value["gateway"])
    subnet = ipaddress.IPv4Network(value["subnet"])
    if gateway not in subnet:
        raise NotReady("代理运行记录不一致。")
    return {"gateway": str(gateway), "subnet": str(subnet)}


def write_state(state):
    fd, name = tempfile.mkstemp(prefix=".jz02-proxy-net-", dir=STATE.parent)
    path = Path(name)
    try:
        with os.fdopen(fd, "w") as output:
            json.dump(state, output)
        os.replace(path, STATE)
    finally:
        path.unlink(missing_ok=True)


@contextmanager
def locked():
    with os.fdopen(os.open(LOCK, os.O_CREAT | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_RDWR, 0o600), "rb+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise NotReady("代理网络操作正在进行。") from None
        yield


def network_status():
    status = {"ready": False, "wan": False, "wlan": False}
    try:
        profiles = {
            tuple(line.split(":")) for line in
            command(NMCLI, "-t", "-f", "NAME,TYPE,DEVICE", "connection", "show", "--active").splitlines()
        }
        cellular = any(len(row) == 3 and row[1] in ("gsm", "cdma") and row[2] in ("wwan0", "wwan0qmi0")
                       for row in profiles)
        if cellular and any(row.get("dev") == "wwan0" for row in ip_json("route", "show", "default")):
            routes = call((IP, "-N", "-j", "-4", "route", "get", "1.1.1.1"), check=False)
            status["wan"] = routes.returncode == 0 and any(
                item.get("dev") == "wwan0" and item.get("prefsrc", item.get("src"))
                for item in json.loads(routes.stdout)
            )
        if ("WIFI", "802-11-wireless", "wlan0") not in profiles:
            return status
        fields = command(NMCLI, "-g", "802-11-wireless.mode,ipv4.method", "connection", "show", "id", "WIFI")
        if fields.splitlines() != ["ap", "shared"]:
            return status
        addresses = []
        for device in ip_json("address", "show", "dev", "wlan0", "scope", "global"):
            if "UP" not in device.get("flags", []):
                continue
            for row in device.get("addr_info", []):
                if row.get("family") == "inet" and not row.get("secondary") and "secondary" not in row.get("flags", []):
                    addresses.append(ipaddress.IPv4Interface(f"{row['local']}/{row['prefixlen']}"))
        if len(addresses) != 1:
            return status
        primary = addresses[0]
        if primary.network.prefixlen == 24 and any(primary.network.subnet_of(net) for net in SCOPE):
            status.update(wlan=True, gateway=str(primary.ip), subnet=str(primary.network))
            status["ready"] = status["wan"]
    except (NotReady, ValueError, KeyError, TypeError):
        return status
    return status


def firewall_plan(state):
    gateway = state["gateway"]
    scope = ["-i", "wlan0", "-s", state["subnet"]]
    public_bypass = [
        ["-m", "addrtype", "--dst-type", "LOCAL,MULTICAST,BROADCAST", "-j", "RETURN"],
        *[["-d", net, "-j", "RETURN"] for net in BYPASS],
    ]
    guard = [
        scope + ["-m", "mark", "--mark", MARK, "-j", "ACCEPT"],
        *[
            scope + ["-d", f"{gateway}/32", "-p", proto, "--dport", DNS_PORT,
                     "-m", "conntrack", "--ctdir", "ORIGINAL", "--ctorigdstport", "53", "-j", "ACCEPT"]
            for proto in ("tcp", "udp")
        ],
        *[["-p", proto, "-m", "multiport", "--dports", f"{DNS_PORT},{PROXY_PORT}", "-j", "DROP"]
          for proto in ("tcp", "udp")],
    ]
    capture = [
        *[["-p", proto, "--dport", "53", "-j", "RETURN"] for proto in ("tcp", "udp")],
        *public_bypass,
        *[["-p", proto, "-j", "TPROXY", "--on-ip", "127.0.0.1",
           "--on-port", PROXY_PORT, "--tproxy-mark", MARK] for proto in ("tcp", "udp")],
    ]
    redirect = [*[["-d", f"{gateway}/32", "-p", proto, "--dport", "53", "-j", "REDIRECT", "--to-ports", DNS_PORT]
                  for proto in ("tcp", "udp")],
                *public_bypass,
                *[["-p", proto, "--dport", "53", "-j", "REDIRECT", "--to-ports", DNS_PORT]
                  for proto in ("tcp", "udp")]]
    return {
        "filter": ("INPUT", [], guard),
        "mangle": ("PREROUTING", scope + ["-m", "mark", "--mark", "0x0/0xffffffff"], capture),
        "nat": ("PREROUTING", scope, redirect),
    }


def rule_tag(args):
    index = args.index("-j")
    return args[:index] + TAG_ARGS + args[index:]


def tagged(args):
    try:
        return args[args.index("--comment") + 1] == TAG
    except (ValueError, IndexError):
        return False


def jumps(rules, builtin, chain):
    for row in rules:
        if row[:2] == ["-A", builtin] and row[-2:] == ["-j", chain] and tagged(row):
            yield row[2:]


def install_chain(table, plan):
    builtin, hook, rules = plan[table]
    chain = CHAINS[table]
    ipt(table, "-N", chain)
    for args in rules:
        ipt(table, "-A", chain, *rule_tag(args))
    insertion = ["-I", builtin, "1"] if table == "filter" else ["-A", builtin]
    ipt(table, *insertion, *rule_tag(hook + ["-j", chain]))


def remove_chain(table):
    chain = CHAINS[table]
    builtin = "INPUT" if table == "filter" else "PREROUTING"
    rules = table_rules(table)
    for args in jumps(rules, builtin, chain):
        ipt(table, "-D", builtin, *args)
    if ["-N", chain] not in rules:
        return
    members = [row for row in rules if row[:2] == ["-A", chain]]
    for row in members:
        if tagged(row):
            ipt(table, "-D", chain, *row[2:])
    # Delete only an empty chain. Unknown rules in the module chain are preserved.
    if not any(not tagged(row) for row in members):
        ipt(table, "-X", chain)
    else:
        raise NotReady("代理专用链包含其他规则，已保留该链。")


def as_number(value):
    return int(str(value), 0)


def fwmark(rule):
    mark = str(rule["fwmark"]).split("/", 1)
    mask = rule.get("fwmask", mark[1] if len(mark) == 2 else "0xffffffff")
    return as_number(mark[0]), as_number(mask)


def policy_routes():
    return [row for row in ip_json("route", "show", "table", "all") if str(row.get("table")) == TABLE]


def check_policy_space():
    if policy_routes():
        raise NotReady("代理所需的路由表已被使用。")
    for row in ip_json("rule", "show"):
        if str(row.get("priority")) == PREFERENCE or str(row.get("table")) == TABLE:
            raise NotReady("代理所需的策略路由编号已被使用。")
        if "fwmark" in row:
            mark, mask = fwmark(row)
            if (mark ^ MARK_VALUE) & mask == 0:
                raise NotReady("代理数据包标记与已有网络规则冲突。")


def own_rule(rule):
    return (str(rule.get("priority")) == PREFERENCE and str(rule.get("table")) == TABLE and
            "fwmark" in rule and fwmark(rule) == (MARK_VALUE, MARK_VALUE) and
            rule.get("iif") == "wlan0" and str(rule.get("protocol")) == ROUTE_PROTOCOL)


def own_route(route):
    return (local_route(route) and route.get("dst") in ("default", "0.0.0.0/0") and
            route.get("dev") == "lo" and str(route.get("protocol")) == ROUTE_PROTOCOL)


def local_route(route):
    # ip -N prints the numeric RTN_LOCAL value as a string.
    return str(route.get("type")) in ("2", "local")


def install_policy(state):
    command(IP, "-4", "route", "add", "local", "0.0.0.0/0", "dev", "lo", "table", TABLE, "proto", ROUTE_PROTOCOL)
    command(IP, "-4", "rule", "add", "pref", PREFERENCE, "iif", "wlan0", "fwmark", MARK,
            "lookup", TABLE, "protocol", ROUTE_PROTOCOL)
    subnet = ipaddress.IPv4Network(state["subnet"])
    client = next(str(address) for address in subnet.hosts() if str(address) != state["gateway"])
    routes = ip_json("route", "get", "203.0.113.39", "from", client, "iif", "wlan0", "mark", hex(MARK_VALUE))
    if not any(local_route(row) and row.get("dev") == "lo" and str(row.get("table")) == TABLE
               for row in routes):
        raise NotReady("透明代理策略路由无法接收热点流量。")


def remove_policy():
    if any(own_rule(row) for row in ip_json("rule", "show")):
        command(IP, "-4", "rule", "del", "pref", PREFERENCE, "iif", "wlan0", "fwmark", MARK,
                "lookup", TABLE, "protocol", ROUTE_PROTOCOL)
    if any(own_route(row) for row in policy_routes()):
        command(IP, "-4", "route", "del", "local", "0.0.0.0/0", "dev", "lo", "table", TABLE, "proto", ROUTE_PROTOCOL)


def listeners():
    return [row.split(None, 6) for row in command(SS, "-4", "-H", "-lntup").splitlines() if row.strip()]


def local_port(row):
    return row[4].rpartition(":")[2] if len(row) >= 5 else ""


def verify_core_listener():
    end = time.monotonic() + 5
    pid = command(SYSTEMCTL, "show", CORE, "-p", "MainPID", "--value").strip()
    if not pid.isdigit() or pid == "0":
        raise NotReady("代理核心尚未启动。")
    expected = {(proto, port) for proto in ("tcp", "udp") for port in (PROXY_PORT, DNS_PORT)}
    while time.monotonic() < end:
        observed = set()
        for row in listeners():
            port = local_port(row)
            if len(row) < 7 or f"pid={pid}," not in row[6]:
                continue
            if port == PROXY_PORT and row[4] == f"127.0.0.1:{PROXY_PORT}":
                observed.add((row[0], port))
            if port == DNS_PORT and row[4].rpartition(":")[0] in ("*", "0.0.0.0"):
                observed.add((row[0], port))
        if expected <= observed:
            return
        time.sleep(0.10)
    raise NotReady("代理核心的透明 TCP、UDP 或 DNS 监听未就绪。")


def cleanup(*, keep_guard=False):
    if read_state() is None:
        return
    failed = False
    for table in ("mangle", "nat"):
        try:
            remove_chain(table)
        except NotReady:
            failed = True
    try:
        remove_policy()
    except NotReady:
        failed = True
    if not keep_guard:
        try:
            remove_chain("filter")
        except NotReady:
            failed = True
    if not keep_guard and not failed:
        STATE.unlink(missing_ok=True)
    if failed:
        raise NotReady("部分代理运行规则未能自动移除。")


def prepare():
    with locked():
        cleanup()
        current = network_status()
        if not ENABLED.is_file() or not lte_selected() or not current["ready"]:
            raise NotReady("蜂窝默认路由或 Wi-Fi 热点未就绪。")
        if "legacy" not in command(IPTABLES, "--version"):
            raise NotReady("透明代理需要与设备共享网络一致的 iptables legacy 后端。")
        if any(local_port(row) in (DNS_PORT, PROXY_PORT) for row in listeners()):
            raise NotReady("代理所需的本地端口已被占用。")
        check_policy_space()
        for table, chain in CHAINS.items():
            if ["-N", chain] in table_rules(table, load=True):
                raise NotReady("代理所需的防火墙链已被使用。")
        state = {key: current[key] for key in ("subnet", "gateway")}
        write_state(state)
        try:
            install_chain("filter", firewall_plan(state))
        except NotReady:
            cleanup()
            raise


def attach():
    with locked():
        state = read_state()
        if state is None:
            raise NotReady("代理网络缺少启动记录。")
        verify_core_listener()
        current = network_status()
        if (not ENABLED.is_file() or not lte_selected() or not current["ready"] or
                any(current[k] != value for k, value in state.items())):
            raise NotReady("代理启动时热点地址或蜂窝网络已变化。")
        check_policy_space()
        plan = firewall_plan(state)
        try:
            install_policy(state)
            install_chain("mangle", plan)
            install_chain("nat", plan)
        except NotReady:
            cleanup(keep_guard=True)
            raise


def counters():
    report = {"tcp_packets": 0, "udp_packets": 0, "dns_packets": 0}
    for table, target in (("mangle", "TPROXY"), ("nat", "REDIRECT")):
        lines = ipt(table, "-n", "-v", "-x", "-L", CHAINS[table]).stdout.splitlines()
        for line in lines:
            parts = line.split()
            if len(parts) < 5 or not parts[0].isdigit() or parts[2] != target:
                continue
            key = "dns_packets" if table == "nat" else f"{parts[3]}_packets"
            if key in report:
                report[key] += int(parts[0])
    return report


def report():
    current = network_status()
    current["attached"] = False
    state = read_state()
    if state is None:
        return current
    try:
        complete = all(list(jumps(table_rules(table), "INPUT" if table == "filter" else "PREROUTING", chain))
                       for table, chain in CHAINS.items())
        current["attached"] = (complete and any(own_rule(row) for row in ip_json("rule", "show")) and
                               any(own_route(row) for row in policy_routes()))
        if current["attached"]:
            current.update(counters())
    except (NotReady, ValueError, KeyError, TypeError):
        pass
    return current


def reconcile():
    status = command(SYSTEMCTL, "show", CORE, "-p", "ActiveState", "--value").strip()
    if not ENABLED.is_file() or not lte_selected() or not network_status()["ready"]:
        if status in ("active", "activating", "reloading"):
            command(SYSTEMCTL, "--no-block", "stop", CORE)
        return
    if status in ("activating", "deactivating", "reloading"):
        return
    if status == "active":
        state = read_state()
        current = report()
        if state and current["attached"] and all(current.get(k) == value for k, value in state.items()):
            return
        command(SYSTEMCTL, "--no-block", "restart", CORE)
    else:
        command(SYSTEMCTL, "--no-block", "start", CORE)


def main():
    if len(sys.argv) != 2 or os.geteuid() != 0:
        return 2
    action = sys.argv[1]
    try:
        if action == "ready":
            return 0 if ENABLED.is_file() and lte_selected() and network_status()["ready"] else 1
        if action == "status":
            print(json.dumps(report(), ensure_ascii=False))
        elif action == "prepare":
            prepare()
        elif action == "attach":
            attach()
        elif action in ("suspend", "detach"):
            with locked():
                cleanup(keep_guard=action == "suspend")
        elif action == "reconcile":
            reconcile()
        else:
            return 2
    except (OSError, ValueError, KeyError, TypeError, NotReady) as error:
        message = str(error) if isinstance(error, NotReady) else "代理网络运行记录或系统回复格式无效。"
        print(message, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
