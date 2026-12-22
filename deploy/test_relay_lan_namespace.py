"""Run as Linux root on JZ02. All packet tests use disposable network namespaces.

Only the NetworkManager association metadata is simulated. The production
forwarder uses real interface addresses, link events, socket binds and TCP.
"""

import argparse
import asyncio
from contextlib import ExitStack
import importlib.util
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import time


FILE = Path(__file__).resolve()
PY = sys.executable
PIN = "ad49ca94-4970-498b-aa1b-31986f836215"
STA = "192.168.237.1"
NEW_STA = "192.168.237.8"
PEER = "192.168.237.2"
CONTAINER = "172.19.213.2"
PORTS = (28441, 28442, 28443)
TARGETS = ("127.0.0.1", PEER, CONTAINER)


def command(*args):
    result = subprocess.run(args, text=True, capture_output=True, timeout=8)
    if result.returncode:
        raise RuntimeError(f"{args!r} failed: {result.stdout}{result.stderr}")
    return result.stdout


async def backend(ip, marker):
    async def serve(reader, writer):
        try:
            writer.write(marker.encode())
            while chunk := await reader.read(8192):
                writer.write(chunk)
                await writer.drain()
        finally:
            writer.close()
    server = await asyncio.start_server(serve, ip, 28601)
    async with server:
        await server.serve_forever()


def read_all(sock):
    result = bytearray()
    while data := sock.recv(8192):
        result.extend(data)
    return bytes(result)


def exchange(host, port, marker, source=None):
    body = bytes(range(256)) * 8
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.settimeout(3)
        if source:
            sock.bind((source, 0))
        sock.connect((host, port))
        sock.sendall(body)
        sock.shutdown(socket.SHUT_WR)
        data = read_all(sock)
        assert data == marker.encode() + body, (port, len(data))


def eventually(check, description):
    deadline = time.monotonic() + 12
    while time.monotonic() < deadline:
        try:
            if check():
                return
        except (OSError, ValueError, subprocess.SubprocessError):
            pass
        time.sleep(0.15)
    raise AssertionError(description)


def run_test(module):
    prefix = "jzr" + secrets.token_hex(3)
    gw, client, container = (prefix + suffix for suffix in ("g", "c", "d"))
    with tempfile.TemporaryDirectory() as temp, ExitStack() as stack:
        root = Path(temp)
        def bg(ns, *argv):
            proc = subprocess.Popen(["ip", "netns", "exec", ns, PY, str(FILE), *map(str, argv)])
            def stop():
                if proc.poll() is None:
                    proc.terminate()
                proc.wait(timeout=5)
            stack.callback(stop)
            return proc

        for ns in (gw, client, container):
            command("ip", "netns", "add", ns)
            stack.callback(command, "ip", "netns", "del", ns)
            command("ip", "-n", ns, "link", "set", "lo", "up")
        for dev, left, right, ns in (("wlan0", STA, PEER, client), ("docker0", "172.19.213.1", CONTAINER, container)):
            command("ip", "-n", gw, "link", "add", dev, "type", "veth", "peer", "name", "peer", "netns", ns)
            for owner, name, addr in ((gw, dev, left), (ns, "peer", right)):
                command("ip", "-n", owner, "address", "add", addr + "/24", "dev", name)
                command("ip", "-n", owner, "link", "set", name, "up")

        # Substitute only NM's active profile readout in this namespace.
        (root / "approved").touch()
        fake_nm = root / "nmcli"
        fake_nm.write_text("#!/bin/sh\ncase \"$*\" in\n"
                           "  'device monitor wlan0') exec sleep 600 ;;\n"
                           f"  *--active*) [ ! -f '{root}/approved' ] || echo '{PIN}:802-11-wireless:wlan0' ;;\n"
                           "  *802-11-wireless.mode*) printf 'JZ02-PROXY-LAN\\ninfrastructure\\n' ;;\n"
                           "esac\n")
        fake_nm.chmod(0o755)
        for ns, addr, marker in zip((gw, client, container), TARGETS, ("L", "W", "D")):
            bg(ns, "--backend", addr, marker)

        runner = bg(gw, "--forward", root, module)
        def ready(phase, addr=None):
            def check():
                assert runner.poll() is None, "production forwarder exited"
                state = json.loads((root / "status.json").read_text())
                return state["phase"] == phase and (not addr or state["address"] == addr)
            eventually(check, f"{phase} {addr or ''}")

        def visitor(*args):
            return command("ip", "netns", "exec", client, PY, str(FILE), *args)

        def exercises(addr):
            visitor("--visit", addr)
        ready("listening", STA)
        exercises(STA)
        print("Three simultaneous TCP clients: loopback, WLAN peer, separate container subnet.", flush=True)

        # A non-LAN source can reach the station address at L2 but must not
        # receive a backend's response, even with an explicit return route.
        foreign = "10.137.9.2"
        command("ip", "-n", client, "address", "add", foreign + "/32", "dev", "peer")
        command("ip", "-n", gw, "route", "add", foreign + "/32", "dev", "wlan0")
        visitor("--denied", STA, foreign)
        print("Off-subnet source denied.", flush=True)
        hold = bg(client, "--hold", STA, root)
        eventually(lambda: (root / "connected").is_file(), "long-lived session")
        # Revoke while the IP is still reachable, so the peer can receive FIN/RST.
        (root / "approved").unlink()
        ready("waiting")
        eventually(lambda: hold.poll() == 0, "existing flow closed on profile revocation")
        visitor("--denied", STA, PEER)
        (root / "approved").touch()
        ready("listening", STA)
        command("ip", "-n", gw, "address", "del", STA + "/24", "dev", "wlan0")
        ready("waiting")
        command("ip", "-n", gw, "address", "add", NEW_STA + "/24", "dev", "wlan0")
        ready("listening", NEW_STA)
        exercises(NEW_STA)
        (root / "approved").unlink()
        ready("waiting")
        visitor("--denied", NEW_STA, PEER)
        print("DHCP address replacement and revocation of Wi-Fi trust closed access.", flush=True)
        # Hold one port; an incomplete mapping set must not be published.
        occupy = bg(gw, "--occupy", NEW_STA, root)
        eventually(lambda: (root / "occupied").is_file(), "conflict fixture")
        (root / "approved").touch()
        ready("error")
        visitor("--denied", NEW_STA, PEER)
        occupy.terminate()
        occupy.wait(timeout=3)
        ready("listening", NEW_STA)
        exercises(NEW_STA)
        print("One occupied port withheld the rule set; releasing it restored all three.", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--module", type=Path, default=FILE.with_name("relay_lan.py"))
    parser.add_argument("--backend", nargs=2)
    parser.add_argument("--forward", nargs=2)
    parser.add_argument("--visit")
    parser.add_argument("--denied", nargs=2)
    parser.add_argument("--hold", nargs=2)
    parser.add_argument("--occupy", nargs=2)
    args = parser.parse_args()
    if args.backend:
        asyncio.run(backend(*args.backend))
    elif args.forward:
        root, module = Path(args.forward[0]), Path(args.forward[1])
        spec = importlib.util.spec_from_file_location("relay_lan_tested", module)
        impl = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(impl)
        impl.NM, impl.RUN = str(root / "nmcli"), root
        routes = [dict(name=addr, target_ip=addr, target_port=28601, public_port=port) for port, addr in zip(PORTS, TARGETS)]
        asyncio.run(impl.Forwarder({"routes": routes, "pin": PIN}).run())
    elif args.visit:
        from concurrent.futures import ThreadPoolExecutor
        with ThreadPoolExecutor(max_workers=3) as pool:
            for job in [pool.submit(exchange, args.visit, port, marker) for port, marker in zip(PORTS, "LWD")]:
                job.result()
    elif args.denied:
        addr, source = args.denied
        try:
            with socket.create_connection((addr, PORTS[0]), timeout=2, source_address=(source, 0)) as sock:
                sock.sendall(b"probe")
                received = sock.recv(16)
        except OSError:
            return
        assert not received, "an untrusted client received backend data"
    elif args.hold:
        host, root = args.hold
        with socket.create_connection((host, PORTS[0]), timeout=12) as sock:
            sock.sendall(b"t")
            assert sock.recv(1) == b"L" and sock.recv(1) == b"t"
            (Path(root) / "connected").touch()
            try:
                assert sock.recv(64) == b""
            except ConnectionResetError:
                pass
    elif args.occupy:
        host, root = args.occupy
        with socket.socket() as sock:
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            sock.bind((host, PORTS[-1]))
            sock.listen()
            (Path(root) / "occupied").touch()
            time.sleep(30)
    else:
        if sys.platform != "linux" or os.geteuid() != 0:
            parser.error("requires Linux root and iproute2 with network namespaces")
        run_test(args.module.resolve())


if __name__ == "__main__":
    main()
