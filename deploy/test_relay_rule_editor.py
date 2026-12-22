import base64
import ipaddress
import os
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import relay_broker as broker


def row(target_port, entry=18080, target="127.0.0.1"):
    return {"name": "服务", "public_port": entry, "target_ip": target, "target_port": target_port}


class SharedRuleEditor(unittest.TestCase):
    def setUp(self):
        tmp = self.enterContext(tempfile.TemporaryDirectory())
        state = Path(tmp)
        (state / "current").mkdir()
        self.key = "ssh-ed25519 " + base64.b64encode(
            b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20" + b"A" * 32).decode()
        (state / "host_ed25519.pub").write_text(self.key)
        self.enterContext(patch.object(broker, "STATE", state))
        self.running = False
        self.boot = False
        self.commands = []

        def ctl(*args, unit=broker.UNIT, check=True):
            if args[0] == "is-enabled":
                return "enabled" if self.boot and unit == broker.LAN_UNIT else "disabled"
            if args[0] == "show":
                return "active" if self.running and unit == broker.LAN_UNIT else "inactive"
            self.commands.append((args[0], unit))
            return ""

        self.enterContext(patch.object(broker, "systemctl", side_effect=ctl))

    def save(self, rows, revision="", **kw):
        return broker.dispatch(dict(action="routes_save", expected_revision=revision, routes=rows, **kw))

    def test_public_only_rule_and_lan_guards(self):
        state = self.save([row(80)])
        rev = state["lan"]["revision"]
        for running, boot in [(True, False), (False, True)]:
            self.running, self.boot = running, boot
            with self.assertRaises(broker.Rejected):
                self.save([row(22)], rev)
        self.assertEqual(self.commands, [])
        self.running, self.boot = False, False
        updated = self.save([row(22)], rev)
        self.assertEqual(updated["lan"]["routes"], [row(22)])
        with self.assertRaises(broker.Rejected):
            self.save([row(80)], rev)
        with self.assertRaises(broker.Rejected):
            broker.dispatch(dict(action="lan_start"))

    def test_final_deletion_preserves_authorization_and_stops_no_services(self):
        broker.write_lan({"pin": "saved-wifi", "routes": [row(80)]})
        rev = broker.revision([row(80)])
        with self.assertRaises(broker.Rejected):
            self.save([], rev)
        for running, boot in [(True, False), (False, True)]:
            self.running, self.boot = running, boot
            with self.assertRaises(broker.Rejected):
                self.save([], rev, confirm_empty=True)
        self.running, self.boot = False, False
        result = broker.dispatch(dict(action="routes_save", expected_revision=rev, confirm_empty=True))
        self.assertEqual(result["lan"]["routes"], [])
        self.assertTrue(result["lan"]["authorized"])
        self.assertEqual(self.commands, [])

    def test_live_address_conflict_preserves_old_listeners(self):
        self.running = True
        old = [row(80)]
        live = "192.168.51.9"
        broker.write_lan({"pin": "station-id", "routes": old})
        station = (ipaddress.IPv4Interface(live + "/24"), {live, "172.17.0.1"})
        with patch.object(broker.lan_forward, "station", return_value=station):
            for target_port, target_ip in [(22, live), (8443, "172.17.0.1"), (18080, live)]:
                with self.assertRaises(broker.Rejected):
                    self.save([row(target_port, target=target_ip)], broker.revision(old))
        self.assertEqual(self.commands, [])
        self.assertEqual(broker.read_lan()["routes"], old)

    def test_authorization_match_only_when_saved_profile_is_known(self):
        from uuid import uuid4

        pin, other = str(uuid4()), str(uuid4())
        folder = broker.STATE
        profile = folder / "station.nmconnection"
        journal = folder / "changing"
        self.enterContext(patch.object(broker, "SAVED_WIFI", profile))
        self.enterContext(patch.object(broker, "RADIO_TRANSACTION", journal))
        real_fstat = os.fstat
        def owned(fd):
            info = real_fstat(fd)
            return SimpleNamespace(st_uid=0, st_mode=info.st_mode, st_size=info.st_size)
        def status():
            return broker.dispatch({"action": "status"})["lan"]
        self.enterContext(patch.object(broker.os, "fstat", side_effect=owned))
        body = ("[connection]\nid=JZ02-PROXY-LAN\nuuid=" + pin + "\ntype=wifi\ninterface-name=wlan0\n"
                "[wifi]\nmode=infrastructure\n[wifi-security]\npsk=ignored\n")
        field = "authorization_matches_profile"
        self.assertFalse(status()["authorized"])
        self.assertNotIn(field, status())
        broker.write_lan({"pin": pin, "routes": []})
        self.assertTrue(status()["authorized"])
        self.assertNotIn(field, status())
        profile.write_text(body)
        profile.chmod(0o600)
        self.assertIs(status()[field], True)
        profile.write_text(body.replace(pin, other))
        self.assertIs(status()[field], False)
        journal.touch()
        self.assertNotIn(field, status())
        journal.unlink()
        profile.write_text(body.replace("infrastructure", "ap"))
        self.assertNotIn(field, status())
        profile.write_text(body)
        profile.chmod(0o644)
        self.assertNotIn(field, status())
        self.assertEqual(self.commands, [])

    def test_confirm_cannot_delete_gateway_or_multiple_rules(self):
        two = [row(80), row(443, entry=10443)]
        self.save(two)
        with self.assertRaises(broker.Rejected):
            self.save([], broker.revision(two), confirm_empty=True)
        one = two[:1]
        edge = {"gateway_host": "edge.example", "node_host": "node.example", "node_port": 30100,
                "public_key": self.key, "routes": one}
        broker.config_path().write_text(broker.sshd_config(edge))
        with self.assertRaises(broker.Rejected):
            self.save([], broker.revision(one), confirm_empty=True)
        self.assertEqual(broker.read_config(), edge)
        self.assertEqual(self.commands, [])


if __name__ == "__main__":
    unittest.main()
