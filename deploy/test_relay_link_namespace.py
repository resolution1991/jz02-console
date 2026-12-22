"""Live dual-stack egress regression. From a root shell on JZ02 run
unshare -n -- /usr/bin/python3 -B test_relay_link_namespace.py
beside relay_link.py, proxy_lan.py, proxy_network.py and relay_broker.py.
Uses only fresh network namespaces, ephemeral peers and the installed service group.
"""

import grp
import json
import os
import subprocess
import sys
import time


def run(*args):
    return subprocess.run(args, check=True, capture_output=True, text=True)


def exercise():
    if os.geteuid() != 0 or os.stat("/proc/self/ns/net").st_ino == os.stat("/proc/1/ns/net").st_ino:
        raise RuntimeError("requires root inside an isolated network namespace")
    import relay_link as link

    gid = grp.getgrnam(link.GROUP).gr_gid
    with subprocess.Popen(["unshare", "-n", "--", "sleep", "120"]) as peer:
        listener = None
        try:
            for _ in range(100):
                if os.stat(f"/proc/{peer.pid}/ns/net").st_ino != os.stat("/proc/self/ns/net").st_ino:
                    break
                time.sleep(0.02)
            else:
                raise RuntimeError("could not create isolated upstream namespace")
            enter = ("nsenter", "-t", str(peer.pid), "-n", "--")
            run("ip", "link", "set", "lo", "up")
            run(*enter, "ip", "link", "set", "lo", "up")
            # Test Internet-like addresses on both links and one on-link private WLAN target.
            peers = []
            for i, interface in enumerate(("wlan0", "wwan0"), 1):
                far = "far" + str(i)
                run("ip", "link", "add", interface, "type", "veth", "peer", "name", far)
                run("ip", "link", "set", far, "netns", str(peer.pid))
                run("ip", "link", "set", interface, "up")
                run(*enter, "ip", "link", "set", far, "up")
                a, b = f"198.18.{i}.1", f"198.18.{i}.2"
                a6, b6 = f"2001:db8:{i}::1", f"2001:db8:{i}::2"
                run("ip", "address", "add", a + "/24", "dev", interface)
                run(*enter, "ip", "address", "add", b + "/24", "dev", far)
                run("ip", "-6", "address", "add", a6 + "/64", "dev", interface, "nodad")
                run(*enter, "ip", "-6", "address", "add", b6 + "/64", "dev", far, "nodad")
                peers.extend((b, b6))
            run("ip", "addr", "add", "192.168.44.1/24", "dev", "wlan0")
            run(*enter, "ip", "addr", "add", "192.168.44.2/24", "dev", "far1")
            peers.append("192.168.44.2")
            # Real Linux bridge for Docker-like destinations; a separate point-to-point
            # interface for USB service addresses. Off-link private targets through the
            # same USB router must continue to be denied under both uplink selections.
            for i, device in enumerate(("usb0", "br-fixture"), 3):
                end = device if device == "usb0" else "veth-edge"
                remote = "far" + str(i)
                run("ip", "link", "add", end, "type", "veth", "peer", "name", remote)
                run("ip", "link", "set", remote, "netns", str(peer.pid))
                if device != end:
                    run("ip", "link", "add", device, "type", "bridge")
                    run("ip", "link", "set", end, "master", device)
                    run("ip", "link", "set", end, "up")
                run("ip", "link", "set", device, "up")
                run(*enter, "ip", "link", "set", remote, "up")
                for option, local, target, bits, extras in (
                    ("-4", f"172.20.{i}.1", f"172.20.{i}.2", "/24", []),
                    ("-6", f"fd12:{i}::1", f"fd12:{i}::2", "/64", ["nodad"]),
                ):
                    run("ip", option, "addr", "add", local + bits, "dev", device, *extras)
                    run(*enter, "ip", option, "addr", "add", target + bits, "dev", remote, *extras)
                    peers.append(target)
            for option, offlink, router, bits, extras in (
                ("-4", "10.203.99.4", "172.20.3.2", "/32", []),
                ("-6", "fd12:ffff::4", "fd12:3::2", "/128", ["nodad"]),
            ):
                run(*enter, "ip", option, "addr", "add", offlink + bits, "dev", "lo", *extras)
                run("ip", option, "route", "add", offlink + bits, "via", router, "dev", "usb0")
                peers.append(offlink)
            listener = subprocess.Popen(
                [
                    *enter,
                    sys.executable,
                    "-u",
                    "-c",
                    "import selectors,socket,sys\ns=selectors.DefaultSelector()\n"
                    "for addr in sys.argv[1:]:\n x=socket.create_server((addr,23450),family=socket.AF_INET6 if ':' in addr else socket.AF_INET); s.register(x,selectors.EVENT_READ)\n"
                    "print('ready')\nwhile True:\n for key,_ in s.select():\n  c,_=key.fileobj.accept(); c.sendall(b'OK'); c.close()",
                    *peers,
                ],
                stdout=subprocess.PIPE,
                text=True,
            )
            if listener.stdout.readline().strip() != "ready":
                raise RuntimeError("servers failed to start")

            def probe(member):
                def drop():
                    os.setgroups([gid] if member else [])
                    os.setgid(65534)
                    os.setuid(65534)

                result = subprocess.run(
                    [
                        sys.executable,
                        "-c",
                        "import json,socket,sys\na=[]\nfor ip in sys.argv[1:]:\n"
                        " try:\n  with socket.create_connection((ip,23450),timeout=1) as s:a.append(s.recv(2)==b'OK')\n"
                        " except OSError:a.append(False)\nprint(json.dumps(a))",
                        *peers,
                    ],
                    check=True,
                    capture_output=True,
                    text=True,
                    preexec_fn=drop,
                )
                return json.loads(result.stdout)

            for mode, expected in [
                ("lan", [True, True, False, False, True] + [True] * 4 + [False] * 2),
                ("lte", [False, False, True, True, True] + [True] * 4 + [False] * 2),
                ("", [True] * len(peers)),
            ]:
                link.apply_guard(mode)
                actual = probe(True)
                if actual != expected or probe(False) != [True] * len(peers):
                    raise AssertionError((mode, actual, expected))
            print("PASS IPv4/IPv6 Wi-Fi and LTE guard, private USB and Linux bridge, off-link reject, unaffected nonmember, removal")
        finally:
            if listener:
                listener.terminate()
                listener.wait(timeout=3)
            peer.terminate()


if __name__ == "__main__":
    exercise()
