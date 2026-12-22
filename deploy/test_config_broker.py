import json
from pathlib import Path
import socket
import tempfile
import unittest
from unittest.mock import patch

import config_broker as broker


PROFILE = b"""[connection]
id=WIFI
uuid=de07f05a-ffbc-44c7-96fc-32d6d4ba89d3
interface-name=wlan0
[wifi]
mode=ap
ssid=Example Home
[wifi-security]
key-mgmt=wpa-psk
psk=example-old-psk
[ipv4]
method=shared
address1=192.168.69.1/24
"""


class BrokerTests(unittest.TestCase):
    def test_offline_wifi_keeps_password_out_of_argv(self):
        password = r" long\new PSK "
        ident = broker.wifi_profile(PROFILE)
        with patch.object(broker, "run", side_effect=lambda argv, content: content) as command:
            updated = broker.offline_wifi(PROFILE, ident, "测试网络", password, "192.168.79.1")
        self.assertIn(br"psk=\slong\\new\sPSK\s", updated)
        self.assertTrue(all(password not in call.args[0] for call in command.mock_calls))
        self.assertEqual(broker.wifi_profile(updated), ident)

    def test_gateway_rejects_connected_route_and_usb_overlap(self):
        addresses = [{"ifname": "wlan0", "addr_info": [{"family": "inet", "local": "192.168.69.1", "prefixlen": 24}]}]
        routes = [{"dev": "wwan0", "dst": "10.1.0.0/30"}, {"dev": "eth0", "dst": "172.22.0.0/16"}, {"dev": "wwan0", "dst": "default"}]

        with patch.object(broker, "run", side_effect=lambda argv: json.dumps(addresses if "address" in argv else routes).encode()):
            self.assertEqual(broker.validate_gateway("192.168.69.1"), "192.168.69.1")
            self.assertEqual(broker.validate_gateway("172.25.40.1"), "172.25.40.1")
            for candidate in ("192.168.68.24", "10.1.0.1", "172.22.44.1", "169.254.2.1", "192.168.70.0", "192.168.70.255", "test"):
                with self.subTest(candidate=candidate), self.assertRaises(broker.Rejected):
                    broker.validate_gateway(candidate)

    def test_wifi_recovery_restores_profile_and_tls_as_transaction(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            wifi, cert, listen, marker = (root / field for field in ("profile", "cert", "listen", ".wifi-transaction"))
            for path, data in ((wifi, PROFILE), (cert, b"old TLS cert"), (listen, broker.listener_rows("192.168.69.1"))):
                path.write_bytes(data)
            with patch.multiple(
                broker, CONFIG=root, PROFILE=wifi, CERT=cert, LISTEN=listen, WIFI_TRANSACTION=marker,
                private_file=lambda path, limit=0: path.read_bytes(),
            ), patch.object(broker, "activate_hotspot") as activate, patch.object(broker, "schedule_web_restart") as restart:
                broker.begin_wifi_transaction(PROFILE, "192.168.69.1", True)
                self.assertEqual(marker.stat().st_mode & 0o777, 0o600)
                for path in (wifi, cert, listen):
                    path.write_bytes(b"interrupted update")
                broker.restore_wifi_transaction(live=False)
                self.assertEqual(wifi.read_bytes(), PROFILE)
                self.assertEqual(cert.read_bytes(), b"old TLS cert")
                self.assertEqual(listen.read_bytes(), broker.listener_rows("192.168.69.1"))
                self.assertFalse(marker.exists())
                activate.assert_not_called()
                restart.assert_not_called()

    def test_protocol_rejects_duplicates_and_oversized_messages(self):
        for line in (b'{"op":"ssh","op":"wifi"}\n', b"x" * (broker.MAX_REQUEST + 1)):
            reader, writer = socket.socketpair()
            with reader, writer:
                writer.sendall(line)
                writer.shutdown(socket.SHUT_WR)
                with self.assertRaises(broker.Rejected):
                    broker.receive(reader)

    def test_managed_ssh_does_not_touch_other_account(self):
        with (
            patch.object(broker, "ssh_password_enabled"),
            patch.object(broker, "managed_ssh", return_value=None),
            patch.object(broker, "get_account", return_value=object()),
            patch.object(broker, "run") as command,
            self.assertRaises(broker.Rejected),
        ):
            broker.update_ssh({"username": "example", "password": "example-Ssh-password"})
        command.assert_not_called()

    def test_root_password_is_sent_via_stdin(self):
        with (
            patch.object(broker, "ssh_password_enabled"),
            patch.object(broker, "managed_ssh", return_value=None),
            patch.object(broker, "run") as command,
        ):
            broker.update_ssh({"username": "root", "password": "example-Ssh-password"})
        command.assert_called_once_with(["/usr/sbin/chpasswd"], content=b"root:example-Ssh-password\n", timeout=10)


if __name__ == "__main__":
    unittest.main()
