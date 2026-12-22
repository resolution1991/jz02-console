"""Exercise only the local event receiver. Does not execute any business actions."""

import json
import os
import socket
import time
from pathlib import Path


def status():
    with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as sock:
        sock.settimeout(2)
        sock.connect("/run/jz02-led.sock")
        sock.sendall(b"status")
        state = json.loads(sock.recv(4096))
        if not state.get("ok") or state["manual"] is not None:
            raise RuntimeError("controller unavailable or manual override in use")
        return state["active"]


def expect(source, timeout=1):
    end = time.monotonic() + timeout
    while True:
        active = status()
        if active["source"] == source:
            print(json.dumps(active), flush=True)
            return
        if time.monotonic() >= end:
            raise RuntimeError(f"expected {source}, got {active}")
        time.sleep(0.05)


def main():
    initial = status()
    baseline = initial["source"]
    if not baseline.startswith("auto-") or initial["priority"] >= 10:
        raise RuntimeError("requires a normal automatic baseline")
    token = str(10000000000 + os.getpid())
    expect(baseline)
    with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as notify:
        notify.settimeout(1)
        notify.connect("/run/jz02-indicators/notify.sock")

        def emit(payload):
            notify.send((payload + " " + token).encode("ascii"))

        emit("signal auto-core")
        time.sleep(0.15)
        expect(baseline)
        pending = set()
        try:
            for op in ["docker-import", "uplink-lan"]:
                emit("start " + op)
                pending.add(op)
                expect("job-" + op)
                time.sleep(0.5)
            emit("success uplink-lan")
            pending.remove("uplink-lan")
            expect("msg-success-uplink-lan")
            expect("job-docker-import", 2.5)
            emit("error docker-import")
            pending.remove("docker-import")
            expect("msg-error-docker-import")
            emit("signal login")
            time.sleep(0.15)
            expect("msg-error-docker-import")
            expect(baseline, 5)
        finally:
            for op in pending:
                emit("error " + op)
    if initial["effect"] == "steady" and initial["brightness"] == 100:
        rgb = tuple(
            int((Path("/sys/class/leds") / name / "brightness").read_text())
            for name in ("red:power", "green:wlan", "blue:wan")
        )
        if rgb != tuple(int(x > 0) for x in bytes.fromhex(initial["colors"][0])):
            raise RuntimeError(f"unexpected pin levels: {rgb}")
        print(json.dumps({"restored": baseline, "levels": rgb}), flush=True)


if __name__ == "__main__":
    main()
