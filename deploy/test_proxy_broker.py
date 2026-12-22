import json
import tempfile
import unittest
from pathlib import Path
from subprocess import CompletedProcess
from unittest.mock import patch

import proxy_broker as broker

OPTIONS = {"fallback": "keep", "preferred_node": "", "extra_rules": ""}
PRIVATE_URL = "https://example.test/subscription?token=local-secret"


class SubscriptionShelfTests(unittest.TestCase):
    def setUp(self):
        folder = self.enterContext(tempfile.TemporaryDirectory())
        root = Path(folder)
        self.enterContext(patch.multiple(
            broker, STATE=root, PROFILES=root / "profiles", ACTIVE=root / "active.json",
            DRAFT=root / "draft.json", SAVED=root / "subscriptions.json", ENABLED=root / "enabled",
        ))
        broker.PROFILES.mkdir()

    def add_profile(self, number, *, remote=False, name=None, replaces=None):
        revision = f"{number:064x}"
        folder = broker.PROFILES / revision
        folder.mkdir()
        row = {
            "digest": revision, "updated_at": "2026-11-30T10:00:00+00:00",
            "source": "url" if remote else "yaml", "url": PRIVATE_URL if remote else "",
            "options": OPTIONS, "meta": {"nodes": 1, "node_names": ["测试节点"], "rule_count": 1,
                                             "groups": ["JZ02-代理"], "protocols": ["VLESS"]},
        }
        if name:
            row["name"] = name
        if replaces:
            row["replaces"] = replaces
        (folder / "profile.json").write_text(json.dumps(row))
        (folder / "config.json").write_text("{}")
        return revision

    def current(self):
        return broker.profile_pointer(broker.ACTIVE)

    def test_applying_a_second_subscription_retains_a_legacy_active_profile(self):
        first = self.add_profile(1, remote=True)
        second = self.add_profile(2, name="新订阅")
        broker.install_pointer(broker.ACTIVE, first)
        broker.install_pointer(broker.DRAFT, second)
        self.assertEqual(broker.saved_revisions(broker.profile(broker.ACTIVE)), [first])

        broker.apply({"digest": second})
        self.assertEqual(self.current(), second)
        self.assertEqual(json.loads(broker.SAVED.read_text()), [second, first])
        self.assertEqual(broker.SAVED.stat().st_mode & 0o777, 0o600)
        self.assertFalse(broker.DRAFT.exists())
        broker.activate({"digest": first})
        self.assertEqual(self.current(), first)
        with patch.object(broker, "read_status", return_value={}), patch.object(broker, "run"):
            status = broker.status()
        self.assertNotIn(PRIVATE_URL, json.dumps(status))
        self.assertEqual(status["active"]["name"], "在线订阅")
        self.assertTrue(status["active"]["can_refresh"])
        self.assertEqual(status["saved"][0]["name"], "新订阅")
        self.assertEqual(status["saved"][0]["meta"]["rule_count"], 1)
        self.assertNotIn("node_names", status["saved"][0]["meta"])

    def test_refresh_stages_a_replacement_and_preserves_the_source_on_failure(self):
        first = self.add_profile(1, remote=True, name="订阅甲")
        second = self.add_profile(2, name="订阅乙")
        updated = self.add_profile(3, remote=True, name="订阅甲", replaces=first)
        broker.install_pointer(broker.ACTIVE, second)
        broker.save_revisions([second, first])

        with patch.object(broker, "stage") as stage:
            broker.refresh({"digest": first})
        stage.assert_called_once_with({"name": "订阅甲", "url": PRIVATE_URL, "options": OPTIONS}, replaces=first)
        self.assertEqual(self.current(), second)
        broker.install_pointer(broker.DRAFT, updated)
        broker.ENABLED.touch()
        with patch.object(broker, "start_or_wait", side_effect=[broker.Rejected("rejected"), None]):
            with self.assertRaises(broker.Rejected):
                broker.apply({"digest": updated})
        self.assertEqual(self.current(), second)
        self.assertEqual(broker.profile_pointer(broker.DRAFT), updated)
        self.assertEqual(json.loads(broker.SAVED.read_text()), [second, first])

        with patch.object(broker, "start_or_wait"):
            broker.apply({"digest": updated})
        self.assertEqual(self.current(), updated)
        self.assertEqual(json.loads(broker.SAVED.read_text()), [updated, second])
        self.assertFalse((broker.PROFILES / first).exists())

    def test_delete_and_discard_require_the_current_digest(self):
        first = self.add_profile(1, remote=True)
        pending = self.add_profile(2, remote=True, replaces=first)
        broker.install_pointer(broker.ACTIVE, first)
        broker.install_pointer(broker.DRAFT, pending)
        broker.ENABLED.touch()
        with self.assertRaises(broker.Rejected):
            broker.delete({"digest": first})
        broker.ENABLED.unlink()
        with self.assertRaises(broker.Rejected):
            broker.delete({"digest": first})
        with self.assertRaises(broker.Rejected):
            broker.discard({"digest": first})
        broker.discard({"digest": pending})
        broker.delete({"digest": first})
        self.assertIsNone(self.current())
        self.assertEqual(broker.saved_revisions(None), [])
        self.assertEqual(list(broker.PROFILES.iterdir()), [])

    def test_shelf_limit_allows_replacement_but_rejects_a_new_slot(self):
        saved = [self.add_profile(i) for i in range(1, 9)]
        broker.save_revisions(saved)
        broker.install_pointer(broker.ACTIVE, saved[0])
        pending = self.add_profile(9)
        broker.install_pointer(broker.DRAFT, pending)
        with self.assertRaises(broker.Rejected):
            broker.apply({"digest": pending})
        self.assertEqual(self.current(), saved[0])
        replacement = self.add_profile(10, replaces=saved[-1])
        broker.install_pointer(broker.DRAFT, replacement)
        broker.apply({"digest": replacement})
        self.assertEqual(json.loads(broker.SAVED.read_text()), [replacement, *saved[:-1]])

    def test_real_rule_page_is_bounded_and_does_not_expose_sources(self):
        digest = self.add_profile(1, remote=True)
        path = broker.PROFILES / digest
        meta = json.loads((path / "profile.json").read_text())
        rules = [f"DOMAIN,node-{index}.example,DIRECT" for index in range(45)] + ["MATCH,DIRECT"]
        meta["meta"].update(rule_count=len(rules)+21, fallback="DIRECT")
        (path / "profile.json").write_text(json.dumps(meta))
        (path / "config.json").write_text(json.dumps({"rules": rules, "proxies": [{"password": "node-secret"}]}))
        broker.install_pointer(broker.ACTIVE, digest)
        with patch.object(broker, "start_or_wait") as start:
            first = broker.dispatch({"op": "rules", "digest": digest})
            later = broker.dispatch({"op": "rules", "digest": digest, "offset": 24})
            start.assert_not_called()
        self.assertEqual(first["rule_page"]["rules"], rules)
        self.assertEqual(later["rule_page"]["rules"], rules[24:])
        self.assertEqual(first["rule_page"]["provider_rows"], 21)
        self.assertEqual(first["rule_page"]["source_fallback"], "DIRECT")
        self.assertNotIn("extra_rules", later["rule_page"])
        for secret in (PRIVATE_URL, "node-secret", "options", "proxies"):
            self.assertNotIn(secret, json.dumps(first))
        for offset in (1, 48, 12000, -1):
            with self.assertRaises(broker.Rejected):
                broker.rule_page({"digest": digest, "offset": offset})
        with self.assertRaises(broker.Rejected):
            broker.rule_page({"digest": "e"*64})

    def test_edit_refuses_stale_version_or_conflicting_draft_before_worker(self):
        current = self.add_profile(1)
        pending = self.add_profile(2)
        broker.install_pointer(broker.ACTIVE, current)
        broker.install_pointer(broker.DRAFT, pending)
        with patch.object(broker, "prepare") as worker:
            for digest in (pending, current):
                with self.assertRaises(broker.Rejected):
                    broker.dispatch({"op":"edit-rules", "digest":digest, "options":OPTIONS})
            worker.assert_not_called()
        self.assertEqual(broker.profile_pointer(broker.DRAFT), pending)
        self.assertEqual(self.current(), current)

    def test_rule_only_apply_inherits_latest_selections_at_capacity(self):
        saved = [self.add_profile(i, remote=True) for i in range(1, 9)]
        candidate = self.add_profile(10, remote=True, replaces=saved[0])
        broker.install_pointer(broker.ACTIVE, saved[0])
        broker.save_revisions(saved)
        folder = broker.PROFILES / candidate
        row = json.loads((folder / "profile.json").read_text())
        row["rule_edit"] = True
        (folder / "profile.json").write_text(json.dumps(row))
        broker.install_pointer(broker.DRAFT, candidate)
        choices = b'{"group":"new selection"}'
        (broker.PROFILES / saved[0] / "selected.json").write_bytes(choices)
        broker.apply({"digest": candidate})
        self.assertEqual(self.current(), candidate)
        self.assertEqual((folder / "selected.json").read_bytes(), choices)
        self.assertEqual(broker.saved_revisions(broker.profile(broker.ACTIVE)), [candidate, *saved[1:]])

    def test_stale_draft_and_active_are_compared_under_write_lock(self):
        base = self.add_profile(1)
        other = self.add_profile(2)
        draft = self.add_profile(3, replaces=base)
        folder = broker.PROFILES / draft
        row = json.loads((folder / "profile.json").read_text())
        row["rule_edit"] = True
        (folder / "profile.json").write_text(json.dumps(row))
        broker.install_pointer(broker.ACTIVE, base)
        broker.save_revisions([base, other])
        broker.install_pointer(broker.DRAFT, draft)
        broker.dispatch({"op":"activate", "digest":other, "expected_active":base})
        actions = [
            {"op":"apply", "digest":draft, "expected_active":base},
            {"op":"apply", "digest":draft},
            {"op":"activate", "digest":base, "expected_active":""},
            {"op":"refresh", "digest":base, "expected_draft":""},
            {"op":"stage", "expected_draft":""},
        ]
        for request in actions:
            with self.assertRaises(broker.Rejected), patch.object(broker, "prepare") as worker:
                broker.dispatch(request)
            worker.assert_not_called()
            self.assertEqual(self.current(), other)
            self.assertEqual(broker.profile_pointer(broker.DRAFT), draft)
        broker.dispatch({"op":"apply", "digest":draft, "expected_active":other})
        self.assertEqual(self.current(), draft)

    def test_large_rule_blocks_are_aligned_and_byte_bounded(self):
        digest = self.add_profile(1)
        path = broker.PROFILES / digest
        broker.install_pointer(broker.ACTIVE, digest)
        for size, pattern in ((12000, "node-{}.example"), (430, ("\\" * 1950) + "{}")):
            rules = ["DOMAIN," + pattern.format(index) + ",DIRECT" for index in range(size - 1)] + ["MATCH,DIRECT"]
            (path / "config.json").write_text(json.dumps({"rules":rules}))
            meta = json.loads((path / "profile.json").read_text())
            meta["meta"].update(rule_count=size, fallback="DIRECT")
            meta["options"]["extra_rules"] = "#" + "\x01" * 32767
            (path / "profile.json").write_text(json.dumps(meta))
            offset = 0
            calls = 0
            while offset < size:
                result = broker.dispatch({"op":"rules", "digest":digest, "offset":offset})
                chunk = result["rule_page"]["rules"]
                self.assertLessEqual(len(json.dumps(chunk,ensure_ascii=False).encode()), broker.RULE_BATCH_BYTES)
                self.assertLess(len(json.dumps(result,ensure_ascii=False).encode())+1, broker.MAX_REPLY)
                self.assertEqual(chunk,rules[offset:offset+len(chunk)])
                self.assertEqual(offset % 24, 0)
                offset += len(chunk)
                calls += 1
            self.assertEqual(offset, size)
            if size == 12000:
                self.assertEqual(calls,16)
            else:
                self.assertGreater(calls,1)


class SharedRadioTests(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.enterContext(patch.multiple(broker, STATE=root, ENABLED=root / "enabled",
                                        MODE=root / "mode.json", RELAY_UPLINK=root / "uplink",
                                        RELAY_LAN_POLICY=root / "lan.json"))
        broker.MODE.write_text('{"mode":"lan"}')
        self.frpc, self.lan, self.auto, self.profile = "inactive", "inactive", False, "trusted"
        self.stop = self.enterContext(patch.object(broker, "stop_core"))
        self.enterContext(patch.object(broker, "run", side_effect=self.run_command))

    def run_command(self, args, **kwargs):
        if args[0] == "/usr/bin/nmcli":
            return CompletedProcess(args, 0, self.profile.encode())
        if args[0] == broker.SYSTEMCTL and args[1] == "show":
            state = self.frpc if args[2] == "jz02-frpc.service" else self.lan
            return CompletedProcess(args, 0, state.encode())
        if args[0:2] == [broker.SYSTEMCTL, "is-enabled"]:
            return CompletedProcess(args, 0 if self.auto else 1, b"")
        self.fail(f"unexpected system command {args}")

    def test_running_pinned_tunnel_rejects_before_proxy_stop_and_permits_recovery(self):
        broker.RELAY_UPLINK.write_text("lan\n")
        self.frpc = "activating"
        with self.assertRaisesRegex(broker.Rejected, "上网方式"):
            broker.dispatch({"op": "mode", "mode": "lte"})
        self.stop.assert_not_called()
        broker.MODE.write_text('{"mode":"lte"}')
        broker.check_relay_radio("lan", "")

    def test_stopped_pinned_client_or_rules_without_authorization_allow_switching(self):
        broker.RELAY_UPLINK.write_text("lan\n")
        broker.RELAY_LAN_POLICY.write_text('{"pin":"","routes":[{}]}')
        self.lan, self.auto = "active", True
        broker.check_relay_radio("lte", "")
        broker.check_relay_radio("lan", "replacement")

    def test_only_active_authorized_lan_blocks_leaving_for_lte(self):
        broker.RELAY_LAN_POLICY.write_text('{"pin":"trusted"}')
        self.lan, self.auto = "active", True
        broker.check_relay_radio("lan", "")
        with self.assertRaisesRegex(broker.Rejected, "停止监听"):
            broker.dispatch({"op": "mode", "mode": "lte"})
        self.stop.assert_not_called()
        self.lan = "inactive"
        broker.check_relay_radio("lte", "")
        with self.assertRaisesRegex(broker.Rejected, "开机监听"):
            broker.check_relay_radio("lan", "replacement")
        self.auto = False
        broker.check_relay_radio("lan", "replacement")

    def test_unrelated_wifi_does_not_lock_current_proxy(self):
        broker.RELAY_LAN_POLICY.write_text('{"pin":"previous"}')
        self.lan, self.auto = "active", True
        broker.check_relay_radio("lan", "replacement")
        broker.check_relay_radio("lte", "")


if __name__ == "__main__":
    unittest.main()
