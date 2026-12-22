import base64
import ipaddress
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import relay_broker as broker
import relay_lan as lan


def route(port, target="127.0.0.1", service_port=5000):
    return {"name": "LAN service", "public_port": port, "target_ip": target, "target_port": service_port}


class NetworkPolicy(unittest.TestCase):
    def test_destination_routes(self):
        ip = ipaddress.IPv4Address("172.22.0.7")
        for dev, prefix, allowed in [("docker0", "172.22.0.0/16", True), ("eth0", "172.22.0.0/24", True),
                                     ("wwan0", "default", False), ("wwan0", "172.22.0.0/24", False),
                                     ("wlan0", "default", True)]:
            with self.subTest(dev=dev), patch.object(lan, "output", side_effect=[
                json.dumps([{"dev": dev}]), json.dumps([{"dev": dev, "dst": prefix}])]):
                if allowed:
                    self.assertEqual(lan.backend_device(ip), dev)
                else:
                    with self.assertRaises(OSError):
                        lan.backend_device(ip)

    def test_management_loop_and_self_forwarding(self):
        local = {"192.168.4.77", "192.168.68.1"}
        for target in ("127.5.5.5", "192.168.4.77", "192.168.68.1"):
            for port in (22, 8443, 17443):
                self.assertTrue(lan.policy_error([route(12345, target, port)], local, "192.168.4.77"))
        self.assertTrue(lan.policy_error([route(12345, "192.168.4.77", 12345)], local, "192.168.4.77"))
        self.assertFalse(lan.policy_error([route(12345, "192.168.4.25", 22)], local, "192.168.4.77"))

    def test_only_approved_station_and_single_address(self):
        devices = [{"ifname": "wlan0", "flags": ["UP", "LOWER_UP"], "addr_info": [
            {"family": "inet", "scope": "global", "local": "192.168.4.77", "prefixlen": 24}]}]
        active = "uuid:802-11-wireless:wlan0"
        profile = "JZ02-PROXY-LAN\ninfrastructure"
        with patch.object(lan, "output", side_effect=[active, profile, json.dumps(devices)]):
            self.assertEqual(str(lan.station("uuid")[0]), "192.168.4.77/24")
        with patch.object(lan, "output", return_value=active):
            self.assertIsNone(lan.station("another-uuid"))
        with patch.object(lan, "output", side_effect=[active, "JZ02-PROXY-LAN\nap"]):
            self.assertIsNone(lan.station("uuid"))
        devices[0]["addr_info"].append(dict(devices[0]["addr_info"][0], local="192.168.4.78"))
        with patch.object(lan, "output", side_effect=[active, profile, json.dumps(devices)]):
            self.assertIsNone(lan.station("uuid"))


class SharedRouting(unittest.TestCase):
    def test_legacy_edge_lan_only_changes_and_revisions(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            (state / "current").mkdir()
            blob = b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20" + b"A" * 32
            key = "ssh-ed25519 " + base64.b64encode(blob).decode()
            (state / "host_ed25519.pub").write_text(key)
            edge = {"gateway_host": "gateway.example", "node_host": "node.example", "node_port": 20000,
                    "public_key": key, "routes": [route(18700)]}
            calls = []
            def ctl(*args, unit=broker.UNIT, check=True):
                calls.append((args[0], unit))
                return {"is-enabled": "disabled", "show": "inactive"}.get(args[0], "")
            with patch.object(broker, "STATE", state), patch.object(broker, "systemctl", side_effect=ctl), \
                    patch.object(broker.subprocess, "run") as run:
                run.return_value.returncode = 0
                # The legacy on-device format has no LAN sidecar.
                broker.config_path().write_text(broker.sshd_config(edge))
                old = broker.dispatch({"action": "status"})
                self.assertEqual(old["lan"]["routes"], edge["routes"])
                changed = broker.dispatch({"action": "lan_save", "expected_revision": old["lan"]["revision"],
                                           "routes": [route(18800)]})
                self.assertEqual(changed["config"]["routes"], [route(18800)])
                with self.assertRaises(broker.Rejected):
                    broker.dispatch({"action": "save", "expected_revision": old["revision"], "config": edge})
                only_lan = broker.dispatch({"action": "clear", "expected_revision": changed["revision"]})
                self.assertEqual(only_lan["lan"]["routes"], [route(18800)])
                self.assertFalse(only_lan["configured"])
                calls.clear()
                updated = broker.dispatch({"action": "lan_save", "routes": [route(18900)],
                                           "expected_revision": only_lan["lan"]["revision"]})
                self.assertNotEqual(updated["revision"], only_lan["revision"])
                self.assertFalse(any(op in {"stop", "start"} and unit == broker.UNIT for op, unit in calls))
                empty = broker.dispatch({"action": "lan_clear", "expected_revision": updated["lan"]["revision"]})
                self.assertEqual(empty["lan"]["routes"], [])


if __name__ == "__main__":
    unittest.main()
