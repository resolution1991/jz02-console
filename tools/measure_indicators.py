"""Measure whole systemd units, including every Go worker, on this Debian host."""

import json
import subprocess
import time
from pathlib import Path


def sample(unit):
    directory = Path("/sys/fs/cgroup/system.slice") / (unit + ".service")
    stats = dict(
        row.split() for row in (directory / "cpu.stat").read_text().splitlines()
    )
    pid = (directory / "cgroup.procs").read_text().strip()
    proc = Path("/proc") / pid
    fields = (proc / "stat").read_text().rsplit(")", 1)[1].split()
    rss = next(
        int(row.split()[1])
        for row in (proc / "status").read_text().splitlines()
        if row.startswith("VmRSS:")
    )
    return (pid, fields[19]), int(stats["usage_usec"]), rss


def state():
    active = json.loads(subprocess.check_output(["jz02-led", "status"]))["active"]
    return {
        "active": active,
        "levels": [
            int((Path("/sys/class/leds") / name / "brightness").read_text())
            for name in ("red:power", "green:wlan", "blue:wan")
        ],
    }


if __name__ == "__main__":
    print(json.dumps(state()), flush=True)
    units = ["jz02-indicators", "jz02-led"]
    previous = {unit: sample(unit) for unit in units}
    start = time.monotonic_ns()
    time.sleep(96)
    elapsed = (time.monotonic_ns() - start) / 1000
    for unit in units:
        identity, usage, rss = sample(unit)
        if previous[unit][0] != identity:
            raise RuntimeError(f"{unit} restarted")
        delta = usage - previous[unit][1]
        print(
            json.dumps(
                {
                    "unit": unit,
                    "elapsed_ms": round(elapsed / 1000),
                    "cpu_usec": delta,
                    "cpu_pct": round(100 * delta / elapsed, 5),
                    "rss_kib": rss,
                }
            )
        )
    print(json.dumps(state()))
