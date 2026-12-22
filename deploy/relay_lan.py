"""Forward JZ02 LAN TCP ports only on the approved NetworkManager Wi-Fi profile."""

import asyncio
import contextlib
import ipaddress
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import uuid


NM = "/usr/bin/nmcli"
IP = "/usr/sbin/ip"
IFACE = "wlan0"
PROFILE = "JZ02-PROXY-LAN"
RUN = Path("/run/jz02-relay-lan")
NETWORKS = tuple(map(ipaddress.ip_network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))
MANAGEMENT_PORTS = {22, 8443, 17443}
MAX_CONNECTIONS = 32


def output(*cmd):
    return subprocess.check_output(cmd, timeout=2, stderr=subprocess.DEVNULL,
                                   env={"LC_ALL": "C", "PATH": "/usr/sbin:/usr/bin:/sbin:/bin"}).decode().strip()


def approved_uuid():
    # Read public NM metadata only. Multiple matching profiles are ambiguous.
    rows = output(NM, "-t", "-f", "NAME,UUID,TYPE", "connection", "show").splitlines()
    ids = [row.split(":")[1] for row in rows if row.startswith(PROFILE + ":") and row.endswith(":802-11-wireless")]
    if len(ids) != 1:
        return ""
    ident = str(uuid.UUID(ids[0]))
    details = output(NM, "-g", "connection.interface-name,802-11-wireless.mode", "connection", "show", "uuid", ident)
    return ident if details.splitlines() == [IFACE, "infrastructure"] else ""


def station(pin):
    if not pin:
        return None
    rows = output(NM, "-t", "-f", "UUID,TYPE,DEVICE", "connection", "show", "--active").splitlines()
    if f"{pin}:802-11-wireless:{IFACE}" not in rows:
        return None
    active = output(NM, "-g", "connection.id,802-11-wireless.mode", "connection", "show", "uuid", pin)
    if active.splitlines() != [PROFILE, "infrastructure"]:
        return None
    addresses = json.loads(output(IP, "-j", "-4", "address", "show"))
    local = set()
    wlan = []
    for dev in addresses:
        for addr in dev.get("addr_info", []):
            if addr["family"] != "inet":
                continue
            local.add(addr["local"])
            if (dev["ifname"] == IFACE and {"UP", "LOWER_UP"} <= set(dev["flags"])
                    and addr["scope"] == "global" and not addr.get("secondary")
                    and not {"tentative", "deprecated", "secondary"} & set(addr.get("flags", []))):
                wlan.append(ipaddress.IPv4Interface(f"{addr['local']}/{addr['prefixlen']}"))
    if len(wlan) != 1 or not any(wlan[0].network.subnet_of(net) for net in NETWORKS):
        return None
    return wlan[0], frozenset(local)


def policy_error(routes, local, listen_ip):
    ports = {r["public_port"] for r in routes}
    for row in routes:
        ip = ipaddress.IPv4Address(row["target_ip"])
        if (str(ip) in local or ip.is_loopback) and row["target_port"] in MANAGEMENT_PORTS:
            return "规则指向本机 SSH 或管理端口"
        if str(ip) == listen_ip and row["target_port"] in ports:
            return "规则指向本服务的监听端口"
    return ""


def backend_device(ip):
    routes = json.loads(output(IP, "-j", "-4", "route", "get", str(ip)))
    if len(routes) != 1 or not routes[0].get("dev"):
        raise OSError("missing backend route")
    dev = routes[0]["dev"]
    if dev == IFACE:
        return dev
    if dev.startswith("wwan"):
        raise OSError("cellular interface is outside the service LAN")
    # Docker bridges and other connected service LANs need their own egress.
    # Consult the matched prefix to distinguish a private route from the WAN default.
    matches = json.loads(output(IP, "-j", "-4", "route", "get", "fibmatch", str(ip)))
    if len(matches) != 1 or matches[0].get("dev") != dev:
        raise OSError("unconfirmed backend route")
    prefix = matches[0].get("dst", "default")
    if prefix == "default" or not any(ipaddress.ip_network(prefix).subnet_of(net) for net in NETWORKS):
        raise OSError("no approved private route")
    return dev


async def pump(reader, writer):
    while data := await reader.read(16384):
        writer.write(data)
        await writer.drain()
    if writer.can_write_eof():
        writer.write_eof()
        await writer.drain()


class Forwarder:
    def __init__(self, policy):
        self.routes = policy["routes"]
        self.pin = policy["pin"]
        self.network = None
        self.servers = []
        self.sessions = set()
        self.generation = 0
        self.probe_task = None
        self.changed = asyncio.Event()
        self.last_status = None

    def report(self, phase, detail="", address=""):
        status = {"phase": phase, "detail": detail, "address": address}
        if status != self.last_status:
            tmp = RUN / "state.tmp"
            tmp.write_text(json.dumps(status), encoding="ascii")
            os.replace(tmp, RUN / "status.json")
            self.last_status = status

    def suspend(self):
        self.generation += 1
        self.network = None
        for server in self.servers:
            server.close()
        self.servers.clear()
        for task in tuple(self.sessions):
            task.cancel()

    async def probe(self):
        if self.probe_task is None or self.probe_task.done():
            self.probe_task = asyncio.create_task(asyncio.to_thread(station, self.pin))
        try:
            return await asyncio.shield(self.probe_task)
        except (OSError, ValueError, subprocess.SubprocessError):
            return None

    def accept(self, reader, writer, route):
        if not self.network or len(self.sessions) >= MAX_CONNECTIONS:
            writer.transport.abort()
            return
        ip = ipaddress.IPv4Address(writer.get_extra_info("peername")[0])
        if ip not in self.network[0].network:
            writer.transport.abort()
            return
        task = asyncio.create_task(self.forward(reader, writer, route, self.generation))
        self.sessions.add(task)
        def done(t):
            self.sessions.discard(t)
            writer.transport.abort()
        task.add_done_callback(done)

    async def forward(self, reader, writer, route, generation):
        upstream = None
        raw = None
        pumps = []
        try:
            current = await self.probe()
            if self.generation != generation or not current or current != self.network:
                self.changed.set()
                return
            raw = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            raw.setblocking(False)
            ip = ipaddress.IPv4Address(route["target_ip"])
            if not ip.is_loopback and str(ip) not in current[1]:
                dev = await asyncio.to_thread(backend_device, ip)
                raw.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, dev.encode() + b"\0")
            await asyncio.wait_for(asyncio.get_running_loop().sock_connect(raw, (str(ip), route["target_port"])), 5)
            remote, upstream = await asyncio.open_connection(sock=raw, limit=16384)
            raw = None
            pumps = [asyncio.create_task(pump(reader, upstream)), asyncio.create_task(pump(remote, writer))]
            await asyncio.gather(*pumps)
            # Let the final bytes drain on a normal half-close. Revocation uses abort.
            for stream in (upstream, writer):
                stream.close()
            await asyncio.wait_for(asyncio.gather(upstream.wait_closed(), writer.wait_closed()), 5)
        except (OSError, ValueError, subprocess.SubprocessError, asyncio.TimeoutError):
            pass
        finally:
            for task in pumps:
                task.cancel()
            if upstream:
                upstream.transport.abort()
            if raw:
                raw.close()
            writer.transport.abort()

    async def reconcile(self):
        generation = self.generation
        current = await self.probe()
        if generation != self.generation:
            return
        if current == self.network and self.servers:
            return
        self.suspend()
        if not current:
            self.report("waiting", "等待已授权 Wi-Fi 连接及局域网 IPv4。")
            return
        addr = str(current[0].ip)
        error = policy_error(self.routes, current[1], addr)
        if error:
            self.report("error", error + "，已暂停全部局域网监听。")
            return
        generation = self.generation
        sockets = []
        try:
            # Reserve the entire rule set before accepting any client.
            for r in self.routes:
                sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
                sockets.append(sock)
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, IFACE.encode() + b"\0")
                sock.bind((addr, r["public_port"]))
            for sock, r in zip(sockets, self.routes):
                server = await asyncio.start_server(lambda rd, wr, route=r: self.accept(rd, wr, route),
                                                    sock=sock, start_serving=False, backlog=16, limit=16384)
                self.servers.append(server)
            await asyncio.gather(*(server.start_serving() for server in self.servers))
            if generation != self.generation:
                self.suspend()
                return
            self.network = current
            self.report("listening", address=addr)
        except OSError:
            self.suspend()
            self.report("error", f"无法绑定全部端口，请检查 TCP {r['public_port']} 的占用和 WLAN 地址。")
        finally:
            if not self.network:
                for sock in sockets:
                    sock.close()

    async def monitor(self, *cmd):
        proc = await asyncio.create_subprocess_exec(*cmd,
                                                   stdout=asyncio.subprocess.PIPE, stderr=subprocess.DEVNULL)
        try:
            while await proc.stdout.readline():
                self.suspend()
                self.report("waiting", "无线接口正在重新验证。")
                self.changed.set()
            raise RuntimeError("wireless link monitor stopped")
        finally:
            with contextlib.suppress(ProcessLookupError):
                proc.kill()
            await proc.wait()

    async def run(self):
        monitors = [
            asyncio.create_task(self.monitor(IP, "monitor", "link", "address", "dev", IFACE)),
            asyncio.create_task(self.monitor("/usr/bin/stdbuf", "-oL", NM, "device", "monitor", IFACE)),
        ]
        for monitor in monitors:
            monitor.add_done_callback(lambda _: self.changed.set())
        try:
            while not any(m.done() for m in monitors):
                self.changed.clear()
                await self.reconcile()
                with contextlib.suppress(asyncio.TimeoutError):
                    await asyncio.wait_for(self.changed.wait(), timeout=4)
            for monitor in monitors:
                if monitor.done():
                    await monitor
        finally:
            self.suspend()
            for monitor in monitors:
                monitor.cancel()
            await asyncio.gather(*monitors, return_exceptions=True)


if __name__ == "__main__":
    directory = Path(os.environ["CREDENTIALS_DIRECTORY"])
    policy = json.loads((directory / "store_lan.json").read_text(encoding="ascii"))
    edge = directory / "store_sshd_config"
    if edge.is_file():
        with edge.open(encoding="ascii") as handle:
            first = handle.readline()
        header = "# JZ02 relay settings "
        if not first.startswith(header):
            sys.exit("invalid edge settings")
        policy["routes"] = json.loads(first[len(header):])["routes"]
    asyncio.run(Forwarder(policy).run())
