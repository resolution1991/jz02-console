"""On-device integration check. Run as root with Python 3, optionally perf or verify."""

import argparse
import json
import os
import random
import signal
import socket
import subprocess
import sys
import time
from contextlib import ExitStack
from itertools import pairwise
from pathlib import Path

RGB = ("red:power", "green:wlan", "blue:wan")
CASES = {
    "off": "off 0 100 000000",
    "steady": "steady 0 100 00FF00",
    "slow": "slow 1000 100 FF0000",
    "fast": "fast 300 100 0000FF",
    "breathe": "breathe 3000 100 00FF00",
    "gradient": "gradient 3000 100 FF0000 00FF00 0000FF",
    "custom": "steady 0 100 FF4066",
}


def log(**row):
    print(json.dumps(row, separators=(",", ":")), flush=True)


def require(ok, reason):
    if not ok:
        raise RuntimeError(reason)


def command(line):
    with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as sock:
        sock.settimeout(3)
        sock.connect("/run/jz02-led.sock")
        payload = line.encode("ascii")
        require(sock.send(payload) == len(payload), "short send")
        response = json.loads(sock.recv(4096))
    require(response.get("ok"), f"{line}: {response}")
    return response["active"]


def apply(name):
    scene = command(f"set verify-led 220 15000 {CASES[name]}")
    require(scene["source"] == "verify-led", f"preempted by {scene}")


def snapshot(proc):
    fields = (proc / "stat").read_text().rsplit(")", 1)[1].split()
    status = dict(
        row.split(":", 1) for row in (proc / "status").read_text().splitlines()
    )
    try:
        ns = int((proc / "schedstat").read_text().split()[0])
    except FileNotFoundError:
        ns = None
    return (
        time.monotonic_ns(),
        fields[19],
        int(fields[11]) + int(fields[12]),
        ns,
        int(status["VmRSS"].split()[0]),
        int(status["voluntary_ctxt_switches"]),
        int(status["nonvoluntary_ctxt_switches"]),
    )


def perf():
    pid = int(
        subprocess.check_output(
            ["systemctl", "show", "-p", "MainPID", "--value", "jz02-led.service"],
            timeout=5,
        )
    )
    require(pid > 1, "no LED daemon")
    proc = Path(f"/proc/{pid}")
    hz = os.sysconf("SC_CLK_TCK")
    log(mode="perf", pid=pid, clk_tck=hz)
    for name in CASES:
        apply(name)
        time.sleep(0.05)
        start, identity, ticks, ns, _, vcs, ivcs = snapshot(proc)
        time.sleep(3)  # No polling or hardware reads during the CPU sample.
        end, now_identity, ticks2, ns2, rss, vcs2, ivcs2 = snapshot(proc)
        require(identity == now_identity, "daemon PID reused")
        require(command("status")["source"] == "verify-led", "lost test source")
        delta = ns2 - ns if ns is not None and ns2 else None
        cpu = delta if delta is not None else (ticks2 - ticks) * 1e9 / hz
        log(
            perf=name,
            elapsed_ms=round((end - start) / 1e6, 1),
            ticks=ticks2 - ticks,
            sched_ns=delta,
            cpu_pct=round(100 * cpu / (end - start), 3),
            rss_kib=rss,
            voluntary=vcs2 - vcs,
            involuntary=ivcs2 - ivcs,
        )


def levels(fds):
    return tuple(int(os.pread(fd, 2, 0)) for fd in fds)


def sample(name, fds):
    # Break phase locking between sample cadence and the 5 ms PWM carrier.
    seconds = {
        "off": 0.2,
        "steady": 0.2,
        "slow": 2,
        "fast": 1.2,
        "breathe": 3,
        "gradient": 3,
        "custom": 0.75,
    }[name]
    bins = {"breathe": 8, "gradient": 12}.get(name, 1)
    sums = [[0, 0, 0] for _ in range(bins)]
    counts = [0] * bins
    edges = []
    previous = None
    apply(name)
    start = time.monotonic()
    time.sleep(0.02)
    while (elapsed := time.monotonic() - start) < seconds:
        rgb = levels(fds)
        group = int(elapsed / seconds * bins)
        counts[group] += 1
        for i, value in enumerate(rgb):
            sums[group][i] += value
        if name in ("slow", "fast") and previous is not None and rgb != previous:
            edges.append(round(elapsed * 1000))
        previous = rgb
        time.sleep(random.uniform(0.0007, 0.0033))
    require(min(counts) >= 10, f"insufficient samples {name}: {counts}")
    duty = [[round(v / n, 3) for v in row] for row, n in zip(sums, counts)]
    log(verify=name, n=sum(counts), rgb=duty, edges_ms=edges)
    if name == "breathe":
        green = [row[1] for row in duty]
        ok = (
            max(green[0], green[7]) < 0.25
            and min(green[3], green[4]) > 0.7
            and all(r == b == 0 for r, _, b in duty)
        )
    elif name == "gradient":
        ok = all(
            duty[4 * i][i] > 0.65
            and 0.05 < duty[4 * i + 1][(i + 1) % 3] < 0.65
            and 0.35 < duty[4 * i + 2][(i + 1) % 3] < 0.95
            for i in range(3)
        )
    elif name in ("slow", "fast"):
        channel, half = (0, 500) if name == "slow" else (2, 150)
        ok = (
            0.35 < duty[0][channel] < 0.65
            and sum(duty[0]) == duty[0][channel]
            and len(edges) >= 3
            and all(abs(b - a - half) < 50 for a, b in pairwise(edges))
        )
    elif name == "custom":
        r, g, b = duty[0]
        ok = r == 1 and abs(g - 64 / 255) < 0.16 and abs(b - 102 / 255) < 0.16
    else:
        ok = duty[0] == [0, int(name == "steady"), 0]
    require(ok, f"unexpected output: {name}")


def verify(fds):
    for name in CASES:
        sample(name, fds)
    apply("steady")
    time.sleep(0.05)
    require(levels(fds) == (0, 1, 0), "base missing")
    try:
        event = command("set verify-led-event 230 400 steady 0 100 0000FF")
        time.sleep(0.05)
        require(
            event["source"] == "verify-led-event" and levels(fds) == (0, 0, 1),
            "event missing",
        )
        time.sleep(0.48)
        # Inspect hardware before status can trigger any pruning.
        require(
            levels(fds) == (0, 1, 0) and command("status")["source"] == "verify-led",
            "automatic expiry failed",
        )
    finally:
        command("clear verify-led-event")
    log(verify="preemption", result="green-blue-green")


def interrupted(sig, _frame):
    raise SystemExit(128 + sig)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "mode", nargs="?", choices=("all", "perf", "verify"), default="all"
    )
    mode = parser.parse_args().mode
    require(os.geteuid() == 0, "root required")
    initial = command("status")
    baseline = initial["source"]
    require(
        baseline == "default"
        or (
            baseline.startswith("auto-")
            and initial["priority"] < 10
            and initial["effect"] == "steady"
        ),
        "another source is active or baseline is not steady",
    )
    with ExitStack() as stack:
        fds = [
            stack.enter_context(
                open(f"/sys/class/leds/{d}/brightness", "rb", buffering=0)
            ).fileno()
            for d in RGB
        ]
        before = levels(fds)
        for sig in (signal.SIGHUP, signal.SIGTERM):
            signal.signal(sig, interrupted)
        try:
            if mode != "verify":
                perf()
            if mode != "perf":
                verify(fds)
        finally:
            active = command("clear verify-led")
            time.sleep(0.05)
            after = levels(fds)
            log(restored=active["source"], before=before, after=after)
        require(active["source"] == baseline and after == before, "baseline changed")


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        log(error=str(error))
        sys.exit(1)
