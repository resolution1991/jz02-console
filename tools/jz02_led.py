#!/usr/bin/env python3
"""Bounded, reversible JZ02V10 LED experiments. Run on the Debian stick."""

import argparse
import fcntl
import os
import re
import signal
import struct
import sys
import time
from contextlib import ExitStack, contextmanager
from itertools import pairwise
from pathlib import Path

TREE = Path("/sys/firmware/devicetree/base")
PLATFORM = Path("/sys/devices/platform/leds")
# The same driver owns the SIM mux. Never enumerate LEDs as write targets.
CHANNELS = (("red:power", 8), ("green:wlan", 6), ("blue:wan", 7))
LEDS = tuple(Path("/sys/class/leds") / name for name, _ in CHANNELS)
PALETTE = ("100", "010", "001", "110", "011", "101", "111")


def active(d):
    selected = re.search(r"\[([^]]+)\]", (d / "trigger").read_text())
    if not selected:
        raise RuntimeError(f"无法读取 {d.name} 的触发器")
    return selected[1]


def brightness():
    return "".join((d / "brightness").read_text().strip() for d in LEDS)


def check_board():
    if b"thwc,jz02v10" not in (TREE / "compatible").read_bytes().split(b"\0"):
        raise RuntimeError("设备型号不匹配")
    if (PLATFORM / "driver").resolve().name != "leds-gpio" or (
        PLATFORM / "of_node"
    ).resolve() != TREE / "leds":
        raise RuntimeError("LED 驱动不匹配")
    phandle = (TREE / "soc@0/pinctrl@1000000/phandle").read_bytes()
    for color, (d, (name, pin)) in enumerate(zip(LEDS, CHANNELS), 1):
        node = TREE / "leds" / ("led-" + name[0])
        if (
            d.resolve() != PLATFORM / "leds" / name
            or f"OF_FULLNAME=/leds/{node.name}"
            not in (d / "uevent").read_text().splitlines()
            or (node / "label").exists()
            or (node / "function").read_bytes() != name.split(":")[1].encode() + b"\0"
            or (node / "color").read_bytes() != struct.pack(">I", color)
            or (node / "gpios").read_bytes() != phandle + struct.pack(">II", pin, 0)
            or (d / "max_brightness").read_text().strip() != "1"
        ):
            raise RuntimeError(f"{name} 的引脚、路径或亮度范围不匹配")


def show(bits):
    for d, bit in zip(LEDS, bits):
        (d / "brightness").write_text(bit + "\n")
    if brightness() != bits:
        raise RuntimeError(f"LED 回读与 {bits} 不符")
    print("RGB", bits, flush=True)


def interrupted(sig, frame):
    raise SystemExit(128 + sig)


@contextmanager
def preview(*, timer=False):
    # A directory lock serializes copies of this script without creating files.
    fd = os.open(PLATFORM, os.O_RDONLY | os.O_DIRECTORY)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise RuntimeError("另一个指示灯预览正在运行") from exc
        if any(active(d) != "none" for d in LEDS):
            raise RuntimeError("已有触发器在使用指示灯，取消预览")
        saved = brightness()
        if saved not in (*PALETTE, "000"):
            raise RuntimeError("无法保存原始亮度")
        handlers = {
            s: signal.signal(s, interrupted)
            for s in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM)
        }
        try:
            yield
        finally:
            for s in handlers:
                signal.signal(s, signal.SIG_IGN)
            try:
                errors = []
                for d, bit in zip(LEDS, saved):
                    try:
                        current = active(d)
                        if timer and d == LEDS[1] and current == "timer":
                            (d / "trigger").write_text("none\n")
                        elif current != "none":
                            errors.append(f"跳过已由 {current} 接管的 {d.name}")
                            continue
                        (d / "brightness").write_text(bit + "\n")
                    except (OSError, RuntimeError) as exc:
                        errors.append(str(exc))
                if (
                    errors
                    or brightness() != saved
                    or any(active(d) != "none" for d in LEDS)
                ):
                    raise RuntimeError(f"恢复 {saved} 失败 {errors}")
                print("restored", saved, flush=True)
            finally:
                for s, handler in handlers.items():
                    signal.signal(s, handler)
    finally:
        os.close(fd)


def blink(seconds):
    show("000")
    green = LEDS[1]
    for attr, value in (
        ("trigger", "timer"),
        ("delay_on", "300"),
        ("delay_off", "700"),
    ):
        (green / attr).write_text(value + "\n")
    print(
        "green",
        active(green),
        *(int((green / k).read_text()) for k in ("delay_on", "delay_off")),
        flush=True,
    )
    time.sleep(seconds)


def pwm(seconds, levels):
    """200 Hz experiment. Estimate high times at write completion, not optically."""
    hz = 200
    period = 1_000_000_000 // hz
    cycles = seconds * hz
    show("000")
    with ExitStack() as stack:
        files = [
            stack.enter_context((d / "brightness").open("r+b", buffering=0))
            for d in LEDS
        ]
        high_since = [None] * 3
        high_ns = [0] * 3
        cpu = time.process_time()
        start = time.monotonic_ns()
        missed = 0
        for i in range(cycles):
            origin = start + i * period
            duty = levels(i / cycles) if callable(levels) else levels
            edges = sorted({0, 100, *duty})
            for a, b in pairwise(edges):
                wait = origin + period * a // 100 - time.monotonic_ns()
                if wait > 0:
                    time.sleep(wait / 1e9)
                if time.monotonic_ns() >= origin + period * b // 100:
                    missed += 1
                    continue
                for j, f in enumerate(files):
                    on = duty[j] > a
                    if on == (high_since[j] is not None):
                        continue
                    if os.pwrite(f.fileno(), b"1\n" if on else b"0\n", 0) != 2:
                        raise OSError("LED 写入不完整")
                    now = time.monotonic_ns()
                    if on:
                        high_since[j] = now
                    else:
                        high_ns[j] += now - high_since[j]
                        high_since[j] = None
        time.sleep(max(0, start + cycles * period - time.monotonic_ns()) / 1e9)
        end = time.monotonic_ns()
        elapsed = end - start
        cpu_pct = (time.process_time() - cpu) * 1e11 / elapsed
        for j, since in enumerate(high_since):
            if since is not None:
                high_ns[j] += end - since
        print(
            f"{hz}Hz target, {elapsed / 1e9:.3f}s, skipped intervals={missed}, "
            f"CPU={cpu_pct:.2f}% of one core, estimated duty (%)",
            *(round(ns * 100 / elapsed, 2) for ns in high_ns),
            flush=True,
        )


def demo():
    for label, levels in (("orange", (100, 25, 0)), ("pink", (100, 15, 40))):
        print(label, levels, flush=True)
        pwm(3, levels)
    print("red -> blue -> red", flush=True)

    def fade(t):
        red = round(100 * abs(2 * t - 1))
        return red, 0, 100 - red

    pwm(6, fade)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_subparsers(dest="action")
    actions.add_parser("status", help="只读检查（默认）")
    actions.add_parser("cycle", help="七色依次显示，每色 3 秒")
    actions.add_parser("demo", help="软件调光演示，共约 12 秒")
    for name in ("show", "blink", "pwm"):
        sub = actions.add_parser(name)
        if name == "show":
            sub.add_argument("bits", choices=("000", *PALETTE))
        if name == "pwm":
            sub.add_argument(
                "duty", nargs=3, type=int, choices=range(101), metavar="百分比"
            )
        sub.add_argument(
            "--seconds", type=int, choices=range(1, 31), default=4, metavar="1..30"
        )
    args = parser.parse_args()
    check_board()
    if args.action in (None, "status"):
        for d, (_, pin), bit in zip(LEDS, CHANNELS, brightness()):
            print(d.name, f"GPIO{pin}", f"{bit}/1", active(d))
        return
    with preview(timer=args.action == "blink"):
        if args.action == "demo":
            demo()
        elif args.action == "pwm":
            pwm(args.seconds, args.duty)
        elif args.action == "blink":
            blink(args.seconds)
        elif args.action == "show":
            show(args.bits)
            time.sleep(args.seconds)
        else:
            show("000")
            time.sleep(2)
            for bits in PALETTE:
                show(bits)
                time.sleep(3)
            show("000")
            time.sleep(1)


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError) as exc:
        sys.exit(f"LED: {exc}")
