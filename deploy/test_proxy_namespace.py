#!/usr/bin/python3
"""Isolated packet-level integration for proxy_network.py and a Linux Mihomo binary."""

from contextlib import ExitStack
import ctypes
import errno
import importlib.util
import json
import os
from pathlib import Path
import secrets
import socket
import socketserver
import struct
import subprocess
import sys
import tempfile
import threading
import time

IP = "/usr/sbin/ip"
IPTABLES = "/usr/sbin/iptables"
GATEWAY = "192.168.198.1"
CLIENT = "192.168.198.2"
UPLINK = "198.18.10.1"
DIRECT = "198.18.10.2"
PROXIED = "198.18.10.3"
DNS_ANSWER = "198.18.10.7"
BASELINE_DNS_ANSWER = "198.18.10.8"
PORT = 18180
SS_PORT = 18480
QUERY = b"\x00\x17\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x05jz02x\x04test\x00\x00\x01\x00\x01"


def run(*args, timeout=6):
    result = subprocess.run(tuple(map(str, args)), capture_output=True, text=True, timeout=timeout)
    if result.returncode:
        raise subprocess.CalledProcessError(result.returncode, tuple(args), result.stdout, result.stderr)
    return result.stdout


def link(name, peer, prefix, peer_prefix, space, gateway=None):
    run(IP, "netns", "add", space)
    run(IP, "link", "add", name, "type", "veth", "peer", "name", peer)
    run(IP, "link", "set", peer, "netns", space)
    run(IP, "address", "add", prefix, "dev", name)
    run(IP, "link", "set", name, "up")
    run(IP, "-n", space, "link", "set", "lo", "up")
    run(IP, "-n", space, "address", "add", peer_prefix, "dev", peer)
    run(IP, "-n", space, "link", "set", peer, "up")
    if gateway:
        run(IP, "-n", space, "route", "add", "default", "via", gateway)


class Echo(socketserver.BaseRequestHandler):
    def handle(self):
        expected = self.client_address[0].encode()
        if isinstance(self.request, tuple):
            _, listener = self.request
            listener.sendto(expected, self.client_address)
        else:
            self.request.recv(100)
            self.request.sendall(expected)


class FakeDNS(socketserver.BaseRequestHandler):
    answer_ip = DNS_ANSWER

    def handle(self):
        query, listener = self.request
        end = 12
        while query[end]:
            end += 1 + query[end]
        question = query[12:end + 5]
        header = query[:2] + b"\x81\x80\x00\x01\x00\x01\x00\x00\x00\x00"
        answer = b"\xc0\x0c\x00\x01\x00\x01\x00\x00\x00\x01\x00\x04" + socket.inet_aton(self.answer_ip)
        listener.sendto(header + question + answer, self.client_address)


class BaselineDNS(FakeDNS):
    answer_ip = BASELINE_DNS_ANSWER


def background_echo(upstream):
    if upstream:
        servers = [kind((target, PORT), Echo) for target in (DIRECT, PROXIED)
                   for kind in (socketserver.TCPServer, socketserver.UDPServer)]
        servers.append(socketserver.UDPServer((DIRECT, 53), FakeDNS))
        for server in servers:
            threading.Thread(target=server.serve_forever, daemon=True).start()
        threading.Event().wait()
    else:
        baseline_dns = socketserver.UDPServer((GATEWAY, 53), BaselineDNS)
        threading.Thread(target=baseline_dns.serve_forever, daemon=True).start()
        socketserver.TCPServer((GATEWAY, 8443), Echo).serve_forever()


def restrict_ipv6():
    """Mirror the core unit's lack of AF_INET6 sockets, even on a dual-stack test host."""
    library = ctypes.CDLL("libseccomp.so.2", use_errno=True)
    libc = ctypes.CDLL(None, use_errno=True)
    class Argument(ctypes.Structure):
        _fields_ = [("index", ctypes.c_uint), ("op", ctypes.c_int),
                    ("first", ctypes.c_uint64), ("second", ctypes.c_uint64)]
    library.seccomp_init.argtypes = [ctypes.c_uint32]
    library.seccomp_init.restype = ctypes.c_void_p
    library.seccomp_syscall_resolve_name.argtypes = [ctypes.c_char_p]
    library.seccomp_rule_add_array.argtypes = [ctypes.c_void_p, ctypes.c_uint32, ctypes.c_int,
                                               ctypes.c_uint, ctypes.POINTER(Argument)]
    library.seccomp_load.argtypes = [ctypes.c_void_p]
    library.seccomp_release.argtypes = [ctypes.c_void_p]
    context = library.seccomp_init(0x7fff0000)
    if not context:
        raise RuntimeError("failed to initialize the IPv4 test sandbox")
    try:
        if libc.prctl(38, 1, 0, 0, 0) != 0:
            raise RuntimeError("could not apply no-new-privileges")
        comparison = Argument(0, 4, socket.AF_INET6, 0)
        syscall = library.seccomp_syscall_resolve_name(b"socket")
        if syscall < 0 or library.seccomp_rule_add_array(
                context, 0x00050000 | errno.EAFNOSUPPORT, syscall, 1, ctypes.byref(comparison)) != 0:
            raise RuntimeError("could not define the IPv4-only socket rule")
        if library.seccomp_load(context) != 0:
            raise RuntimeError("could not load the IPv4-only socket rule")
    finally:
        library.seccomp_release(context)


def client(proto, ip, port, expected=DNS_ANSWER):
    dns = proto.startswith("dns-")
    tcp = proto.endswith("tcp")
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM if tcp else socket.SOCK_DGRAM) as channel:
        channel.settimeout(1)
        channel.connect((ip, int(port)))
        payload = QUERY if dns else b"fixture"
        if dns and tcp:
            payload = struct.pack("!H", len(payload)) + payload
        channel.sendall(payload)
        if dns and tcp:
            header = channel.recv(2, socket.MSG_WAITALL)
            size = struct.unpack("!H", header)[0]
            data = channel.recv(size, socket.MSG_WAITALL)
        else:
            data = channel.recv(4096)
    if dns:
        assert len(data) > 16 and data[-4:] == socket.inet_aton(expected), data.hex()
        print("DNS OK")
    else:
        print(data.decode())


def network_module(path):
    spec = importlib.util.spec_from_file_location("proxy_network_fixture", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def child(stack, logs, *args):
    output = stack.enter_context(logs.open("wb"))
    process = subprocess.Popen(tuple(map(str, args)), stdout=output, stderr=subprocess.STDOUT,
                               env=os.environ | {"GOMAXPROCS": "2", "GOMEMLIMIT": "70MiB"})
    def terminate():
        if process.poll() is None:
            process.terminate()
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
    stack.callback(terminate)
    return process


def packet_test(network_path, binary, parent_net, parent_mount):
    # No host network or mount mutation even if unshare is unavailable.
    if os.readlink("/proc/self/ns/net") == parent_net or os.readlink("/proc/self/ns/mnt") == parent_mount:
        raise RuntimeError("network and mount namespaces must both be private")
    if [row["ifname"] for row in json.loads(run(IP, "-j", "link", "show"))] != ["lo"]:
        raise RuntimeError("packet test refused an existing network namespace")
    run("/usr/bin/mount", "--make-rprivate", "/")
    run("/usr/bin/mount", "-t", "tmpfs", "-o", "mode=0755,size=8m", "tmpfs", "/run")
    run(IP, "link", "set", "lo", "up")
    link("wlan0", "appeer", GATEWAY + "/24", CLIENT + "/24", "ap", GATEWAY)
    link("wwan0", "wanpeer", UPLINK + "/24", DIRECT + "/24", "wan")
    link("usb0", "usbpeer", "192.168.68.1/24", "192.168.68.2/24", "usb", "192.168.68.1")
    run(IP, "-n", "wan", "address", "add", PROXIED + "/32", "dev", "wanpeer")
    run(IP, "route", "add", "default", "via", DIRECT)
    run("/usr/sbin/sysctl", "-qw", "net.ipv4.ip_forward=1")
    run(IPTABLES, "-t", "nat", "-A", "POSTROUTING", "-o", "wwan0", "-j", "MASQUERADE")

    network = network_module(network_path)
    actual_call = network.call
    def diagnostic_call(args, *, timeout=5, check=True):
        result = actual_call(args, timeout=timeout, check=False)
        if check and result.returncode:
            raise network.NotReady(f"{args[0]} ({' '.join(args[1:4])}): {result.stderr.strip()}")
        return result
    network.call = diagnostic_call
    state = {"ready": True, "wlan": True, "wan": True, "subnet": "192.168.198.0/24", "gateway": GATEWAY}
    network.network_status = lambda: state.copy()
    network.ENABLED = Path("/run/enabled")
    network.ENABLED.touch(mode=0o600)
    self_path = str(Path(__file__).resolve())

    with tempfile.TemporaryDirectory(prefix="jz02-proxy-packet-") as folder, ExitStack() as processes:
        work = Path(folder)
        password = secrets.token_urlsafe(18)
        (work / "proxy-dir").mkdir()
        (work / "router-dir").mkdir()
        proxy_config = {"ipv6": False, "allow-lan": True, "log-level": "warning", "mode": "rule",
                        "listeners": [{"name": "fixture-ss", "type": "shadowsocks", "port": SS_PORT, "listen": DIRECT,
                                       "cipher": "aes-128-gcm", "password": password, "udp": True}],
                        "rules": ["MATCH,DIRECT"]}
        router_config = {"interface-name": "wwan0", "ipv6": False, "allow-lan": True, "log-level": "warning",
                         "mode": "rule", "listeners": [{"name": "jz02-tproxy", "type": "tproxy", "listen": "127.0.0.1",
                                                        "port": 17895, "udp": True}],
                         "dns": {"enable": True, "listen": "0.0.0.0:15353", "enhanced-mode": "redir-host", "ipv6": False,
                                 "nameserver": [DIRECT]},
                         "proxies": [{"name": "fixture-ss", "type": "ss", "server": DIRECT, "port": SS_PORT,
                                      "cipher": "aes-128-gcm", "password": password, "udp": True}],
                         "rules": [f"IP-CIDR,{PROXIED}/32,fixture-ss,no-resolve", "MATCH,DIRECT"]}
        (work / "server.json").write_text(json.dumps(proxy_config))
        (work / "router.json").write_text(json.dumps(router_config))
        child(processes, work / "upstream.log", IP, "netns", "exec", "wan", sys.executable, self_path, "--echo-wan")
        child(processes, work / "local.log", sys.executable, self_path, "--echo-local")
        child(processes, work / "proxy.log", IP, "netns", "exec", "wan", sys.executable, self_path,
              "--core", binary, "-d", work / "proxy-dir", "-f", work / "server.json")

        network.prepare()
        processes.callback(network.cleanup)
        router = child(processes, work / "router.log", sys.executable, self_path, "--core", binary,
                       "-d", work / "router-dir", "-f", work / "router.json")
        real_command = network.command
        network.command = lambda *args: str(router.pid) if args[0] == network.SYSTEMCTL else real_command(*args)
        network.attach()
        assert network.report()["attached"]

        def probe(space, proto, target, port, *expected):
            return run(IP, "netns", "exec", space, sys.executable, self_path, "--client", proto, target, port,
                       *expected).strip()

        # Router traffic exits via .1. The encrypting peer uses an address on the WAN fixture.
        for proto in ("tcp", "udp"):
            assert probe("ap", proto, DIRECT, PORT) == UPLINK
            assert probe("ap", proto, PROXIED, PORT) in (DIRECT, PROXIED)
            assert probe("ap", "dns-" + proto, GATEWAY, 53) == "DNS OK"
        assert probe("ap", "tcp", GATEWAY, 8443) == CLIENT
        assert probe("usb", "tcp", PROXIED, PORT) == UPLINK
        try:
            probe("ap", "dns-udp", GATEWAY, 15353)
        except subprocess.CalledProcessError:
            pass
        else:
            raise RuntimeError("direct access to the internal DNS port was not blocked")
        status = network.report()
        assert status["tcp_packets"] > 0 and status["udp_packets"] > 0 and status["dns_packets"] >= 2
        sample = Path(f"/proc/{router.pid}/smaps_rollup")
        if sample.is_file():
            pss = next((line.split()[1] for line in sample.read_text().splitlines() if line.startswith("Pss:")), "?")
            print(f"fixture Mihomo PSS: {pss} KiB", flush=True)
        network.cleanup(keep_guard=True)
        assert probe("ap", "tcp", PROXIED, PORT) == UPLINK
        assert probe("ap", "dns-udp", GATEWAY, 53, BASELINE_DNS_ANSWER) == "DNS OK"
        router.terminate()
        router.wait(timeout=4)
        network.cleanup()
        assert not network.report()["attached"]
        assert all(chain not in run(IPTABLES, "-t", table, "-S")
                   for table, chain in network.CHAINS.items()) and not network.policy_routes()
        print("namespace PASS: DIRECT/Shadowsocks TCP and UDP, TCP/UDP DNS, LAN management, RNDIS bypass, guarded DNS, teardown", flush=True)


if __name__ == "__main__":
    args = sys.argv[1:]
    if args == ["--echo-wan"]:
        background_echo(True)
    elif args == ["--echo-local"]:
        background_echo(False)
    elif args and args[0] == "--client":
        client(*args[1:])
    elif args and args[0] == "--core":
        restrict_ipv6()
        os.execv(args[1], args[1:])
    elif args and args[0] == "--inside":
        if os.geteuid() != 0 or len(args) != 5:
            sys.exit("root and two new namespaces are required")
        packet_test(*args[1:])
    else:
        if os.geteuid() != 0 or len(args) != 2:
            sys.exit("usage: python3 test_proxy_namespace.py /path/to/proxy_network.py /path/to/linux-mihomo")
        network_path, binary = (str(Path(value).resolve(strict=True)) for value in args)
        command = ["/usr/bin/unshare", "--mount", "--net", "--pid", "--fork", "--kill-child", "--mount-proc",
                   sys.executable, str(Path(__file__).resolve()), "--inside", network_path, binary,
                   os.readlink("/proc/self/ns/net"), os.readlink("/proc/self/ns/mnt")]
        sys.exit(subprocess.run(command, check=False, timeout=65).returncode)
