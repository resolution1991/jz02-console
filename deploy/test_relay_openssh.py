"""Offline two-listener OpenSSH integration fixture invoked by TestRelayOpenSSH.

All sockets bind to loopback. Each run gets fresh keys, listener ports and a
private working directory. The forwarding restrictions come from relay_broker.
"""

import getpass
import json
import re
import shutil
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
from contextlib import ExitStack, contextmanager
from pathlib import Path

import relay_broker


@contextmanager
def server(handler):
    class Server(socketserver.ThreadingTCPServer):
        daemon_threads = True

    with Server(("127.0.0.1", 0), handler) as instance:
        strand = threading.Thread(target=instance.serve_forever, kwargs={"poll_interval": 0.03})
        strand.start()
        try:
            yield instance.server_address[1]
        finally:
            instance.shutdown()
            strand.join()


@contextmanager
def child(argv, logfile):
    with logfile.open("ab") as logs:
        process = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=logs, stderr=logs)
        try:
            yield process
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=3)


def free_ports(count):
    with ExitStack() as stack:
        sockets = [stack.enter_context(socket.socket()) for _ in range(count)]
        for sock in sockets:
            sock.bind(("127.0.0.1", 0))
        return [sock.getsockname()[1] for sock in sockets]


def key(directory, name):
    file = directory / name
    subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-f", str(file), "-N", ""], check=True)
    return " ".join(file.with_suffix(".pub").read_text().split()[:2])


def transfer(port, packet):
    with socket.create_connection(("127.0.0.1", port), timeout=2) as conn:
        conn.sendall(packet)
        with conn.makefile("rb") as reader:
            return reader.read(1 << 16)


def wait_until(callback):
    deadline = time.monotonic() + 8
    while not callback():
        if time.monotonic() >= deadline:
            raise RuntimeError("Timed out waiting for test SSH endpoint")
        time.sleep(0.04)


def pipe(source, target):
    try:
        while block := source.recv(65536):
            target.sendall(block)
    except OSError:
        pass
    finally:
        try:
            target.shutdown(socket.SHUT_WR)
        except OSError:
            pass


def run(directory, stack):
    pins = key(directory, "host")
    edge = key(directory, "edge")
    hits = {"http": 0, "tcp": 0, "denied": 0, "uplink": 0}
    payload = b"\x00\xff\x01relay\x00"
    backend_reply = b"\x8f\x00" + payload[::-1]

    class Web(socketserver.StreamRequestHandler):
        def handle(self):
            if self.rfile.readline(128).startswith(b"GET /probe HTTP/"):
                hits["http"] += 1
                self.wfile.write(b"HTTP/1.0 200 OK\r\nContent-Length: 6\r\n\r\nJZ02-A")

    class Binary(socketserver.StreamRequestHandler):
        def handle(self):
            if self.rfile.read(len(payload)) == payload:
                hits["tcp"] += 1
                self.wfile.write(backend_reply)

    class Denied(socketserver.BaseRequestHandler):
        def handle(self):
            hits["denied"] += 1

    class TCPPort(socketserver.BaseRequestHandler):
        def handle(self):
            hits["uplink"] += 1
            with socket.create_connection(("127.0.0.1", ssh_port), timeout=2) as upstream:
                upstream.settimeout(None)
                sender = threading.Thread(target=pipe, args=(self.request, upstream), daemon=True)
                sender.start()
                pipe(upstream, self.request)
                sender.join(timeout=3)

    web_target, tcp_target, denied_target, ingress = (
        stack.enter_context(server(cls)) for cls in (Web, Binary, Denied, TCPPort)
    )
    ssh_port, web_in, tcp_in, denied_in = free_ports(4)
    config = {
        "gateway_host": "relay.example.org",
        "node_host": "127.0.0.1",
        "node_port": ingress,
        "public_key": edge,
        "routes": [
            {"name": "Web", "public_port": web_in, "target_ip": "127.0.0.1", "target_port": web_target},
            {
                "name": "Binary",
                "public_port": tcp_in,
                "target_ip": "127.0.0.1",
                "target_port": tcp_target,
            },
        ],
    }
    # Go uses the real gateway exporter with these values and returns both files.
    print(json.dumps({"config": config, "host_key": pins}), flush=True)
    exports = json.loads(sys.stdin.readline())
    name = getpass.getuser()
    hostfile = directory / "host"
    raw_server = relay_broker.sshd_config(config)
    cfg = raw_server.decode() if isinstance(raw_server, bytes) else raw_server
    cfg = cfg.replace(
        "AuthorizedKeysCommand /usr/bin/echo ", "AuthorizedKeysCommand " + shutil.which("echo") + " "
    )
    replace = {
        "Port": str(ssh_port),
        "ListenAddress": "127.0.0.1",
        "HostKey": str(hostfile),
        "PidFile": str(directory / "pid"),
        "AllowUsers": name,
        "AuthorizedKeysCommandUser": name,
    }
    for option, value in replace.items():
        cfg = re.sub(
            r"^" + option + r"[ \t]+.*$", option + " " + value, cfg, flags=re.IGNORECASE | re.MULTILINE
        )
    if not re.search(r"^Port\s", cfg, re.IGNORECASE | re.MULTILINE):
        cfg = "Port " + str(ssh_port) + "\n" + cfg
    if not re.search(r"^PidFile\s", cfg, re.IGNORECASE | re.MULTILINE):
        cfg = "PidFile " + str(directory / "pid") + "\n" + cfg
    sshd_cfg = directory / "sshd_config"
    sshd_cfg.write_text(cfg)
    conf = exports["ssh_config"]
    alias = re.search(r"^\s*Host\s+(\S+)", conf, re.IGNORECASE | re.MULTILINE)[1]
    for option, value in {
        "User": name,
        "IdentityFile": directory / "edge",
        "UserKnownHostsFile": directory / "known_hosts",
    }.items():
        conf = re.sub(
            r"^[ \t]*" + option + r"\s+.*$",
            "    " + option + " " + str(value),
            conf,
            flags=re.IGNORECASE | re.MULTILINE,
        )
    forwards = re.findall(r"^\s*LocalForward\s+(\S+)\s+(\S+)\s*$", conf, re.IGNORECASE | re.MULTILINE)
    assert len(forwards) == 2 and {int(bind.split(":")[-1]) for bind, _ in forwards} == {web_in, tcp_in}
    for bind, _ in forwards:
        conf = conf.replace(bind, "127.0.0.1:" + bind.split(":")[-1], 1)
    assert re.search(r"StrictHostKeyChecking\s+yes\b", conf, re.IGNORECASE)
    (directory / "known_hosts").write_text(exports["known_hosts"])
    ssh_cfg = directory / "ssh_config"
    ssh_cfg.write_text(conf)
    ctl = str(directory / "control")
    base = ["ssh", "-F", str(ssh_cfg), "-S", ctl]
    sshd = shutil.which("sshd") or "/usr/sbin/sshd"
    sshlog = directory / "sshd.log"
    edge_log = directory / "edge.log"
    daemon = stack.enter_context(child([sshd, "-D", "-e", "-f", str(sshd_cfg)], sshlog))

    def ready():
        if daemon.poll() is not None:
            raise RuntimeError(sshlog.read_text())
        try:
            with socket.create_connection(("127.0.0.1", ssh_port), timeout=0.2) as probe:
                return probe.recv(4) == b"SSH-"
        except OSError:
            return False

    wait_until(ready)
    master = stack.enter_context(child(base + ["-M", "-N", alias], edge_log))

    def connected():
        if master.poll() is not None:
            raise RuntimeError(edge_log.read_text() + sshlog.read_text())
        return Path(ctl).exists()

    wait_until(connected)
    assert transfer(web_in, b"GET /probe HTTP/1.0\r\n\r\n").endswith(b"JZ02-A")
    assert transfer(tcp_in, payload) == backend_reply

    def ssh(*args):
        return subprocess.run(base + list(args), check=False, capture_output=True, timeout=5)

    assert ssh("-O", "check", alias).returncode == 0
    assert (
        ssh("-O", "forward", "-L", f"127.0.0.1:{denied_in}:127.0.0.1:{denied_target}", alias).returncode
        == 0
    )
    try:
        assert transfer(denied_in, b"probe") == b""
    except ConnectionResetError:
        pass
    assert hits == {"http": 1, "tcp": 1, "denied": 0, "uplink": 1}, hits
    remote = ssh("-O", "forward", "-R", f"127.0.0.1:0:127.0.0.1:{web_target}", alias)
    assert remote.returncode != 0 and b"forwarding failed" in remote.stderr, remote.stderr
    # OpenSSH may retry directly when a multiplexed shell channel is refused.
    refused = ssh("-o", "SessionType=default", alias, "true")
    assert refused.returncode != 0 and any(
        marker in refused.stderr
        for marker in (
            b"session open refused",
            b"administratively prohibited",
            b"Session open refused",
            b"open failed",
        )
    ), refused.stderr
    wrong = key(directory, "wrong")
    untrusted_config = directory / "untrusted_config"
    untrusted_config.write_text(conf.replace(str(directory / "edge"), str(directory / "wrong")))
    unauthorized = subprocess.run(
        [
            "ssh",
            "-F",
            str(untrusted_config),
            "-S",
            "none",
            "-o",
            "ClearAllForwardings=yes",
            alias,
            "true",
        ],
        check=False,
        capture_output=True,
        timeout=5,
    )
    assert unauthorized.returncode != 0 and b"Permission denied (publickey)" in unauthorized.stderr, (
        unauthorized.stderr
    )
    # The server key must be pinned even if the relay's socket is reachable.
    (directory / "known_hosts").write_text(exports["known_hosts"].replace(pins, wrong))
    wrong_pin = subprocess.run(
        [
            "ssh",
            "-F",
            str(ssh_cfg),
            "-S",
            "none",
            "-o",
            "ClearAllForwardings=yes",
            "-o",
            "SessionType=default",
            alias,
            "true",
        ],
        check=False,
        capture_output=True,
        timeout=5,
    )
    assert wrong_pin.returncode != 0 and b"Host key verification failed" in wrong_pin.stderr, (
        wrong_pin.stderr
    )
    print(
        "two loopback listeners, HTTP + binary payload, one upstream TCP, denied target/reverse-forward/session, wrong client key and host pin rejected",
        flush=True,
    )


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="relay-", dir="/tmp") as work, ExitStack() as cleanup:
        run(Path(work), cleanup)
