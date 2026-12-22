import tempfile
from pathlib import Path
from unittest import TestCase
from unittest.mock import patch

import relay_link as link


class LinkTests(TestCase):
    def test_same_mode_running_proxy_can_enroll_without_restarting_proxy_or_radio(self):
        with tempfile.TemporaryDirectory() as room:
            d = Path(room)
            enabled = d / "enabled"
            enabled.touch()
            with (
                patch.multiple(link, GUARD=d / "guard", GUARD_LOCK=d / "lock"),
                patch.multiple(link.lan, BROKER_LOCK=d / "proxylock", ENABLED=enabled, PROFILE=d / "wifi"),
                patch.object(link.lan, "selected_mode", return_value="lte"),
                patch.object(link.lan, "change_mode") as change,
                patch.object(link, "apply_guard") as guard,
            ):
                link.switch({"mode": "lte"})
                self.assertEqual(link.selected_guard(), "lte")
                change.assert_not_called()
                guard.assert_called_with("lte")
                with self.assertRaises(link.Rejected):
                    link.switch({"mode": "lan", "ssid": "Lab", "wifi_password": "exampleWifiPass"})
                change.assert_not_called()
                self.assertTrue(enabled.exists())

    def test_network_failure_restores_original_guard_and_saved_mode(self):
        with tempfile.TemporaryDirectory() as room:
            d = Path(room)
            (d / "guard").write_text("lte\n")
            with (
                patch.multiple(link, GUARD=d / "guard", GUARD_LOCK=d / "lock"),
                patch.multiple(
                    link.lan, BROKER_LOCK=d / "proxylock", ENABLED=d / "enabled", PROFILE=d / "missing"
                ),
                patch.object(link.lan, "service_status", return_value="inactive"),
                patch.object(link.lan, "selected_mode", return_value="lte"),
                patch.object(link.lan, "change_mode", side_effect=link.Rejected("网络未激活")),
                patch.object(link, "apply_guard") as apply,
            ):
                with self.assertRaises(link.Rejected):
                    link.switch({"mode": "lan", "ssid": "TestNet", "wifi_password": "validPassword19"})
                self.assertEqual([c.args[0] for c in apply.call_args_list], ["lan", "lte"])
                self.assertEqual(link.selected_guard(), "lte")

    def test_node_status_uses_current_invocation_and_labels_saved_fallback(self):
        from subprocess import CompletedProcess

        invocation = "a" * 32

        def observed(argv):
            if "systemctl" in argv[0]:
                return CompletedProcess(argv, 0, "ActiveState=active\nInvocationID=" + invocation + "\n")
            self.assertIn("_SYSTEMD_INVOCATION_ID=" + invocation, argv)
            return CompletedProcess(argv, 0, "正在连接节点 [example.natfrp.cloud, tcp]\n")

        with (
            patch.object(link, "command", side_effect=observed),
            patch.object(link.relay, "read_config") as config,
        ):
            self.assertEqual(link.node_for_status(), ("example.natfrp.cloud", "frpc"))
            config.assert_not_called()
        stopped = CompletedProcess([], 0, "ActiveState=inactive\nInvocationID=\n")
        with (
            patch.object(link, "command", return_value=stopped) as probe,
            patch.object(link.relay, "read_config", return_value={"node_host": "saved.example.test"}),
        ):
            self.assertEqual(link.node_for_status(), ("saved.example.test", "gateway"))
            self.assertEqual(probe.call_count, 1)

    def test_rollback_waits_for_activating_original_profile_and_dhcp(self):
        saved = {"id": "original", "auto": True}
        samples = [
            {"wlan": False, "lan_ip": "", "ready": False},
            {"wlan": True, "lan_ip": "", "ready": False},
            {"wlan": True, "lan_ip": "192.168.50.20", "ready": False},
        ]
        with (
            patch.object(link.lan, "suppress_originals"),
            patch.object(link.lan, "station", side_effect=samples),
            patch.object(link.lan, "active_wifi", return_value={"original"}),
            patch.object(link.lan, "activate") as activate,
            patch.object(link.lan.time, "sleep") as sleep,
        ):
            state = link.lan.use_station(saved, {}, require_uplink=False, recovering=True)
        activate.assert_not_called()
        self.assertEqual(sleep.call_count, 2)
        self.assertEqual(state["lan_ip"], "192.168.50.20")
