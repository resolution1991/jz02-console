import io
import json
import os
import struct
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import call, patch

import docker_broker as broker

CID = "a" * 64
IMAGE = "sha256:" + "d" * 64
PATH = "/containers/" + CID
ARM64 = {"Os": "linux", "Architecture": "arm64"}


class DockerBrokerTest(unittest.TestCase):
    def test_socket_rejects_all_other_local_peers_without_reading_input(self):
        with (
            patch.object(broker.socket, "SO_PEERCRED", 17, create=True),
            patch.object(broker.socket, "socket") as sock,
            patch.object(broker.pwd, "getpwnam", return_value=SimpleNamespace(pw_uid=123)),
            patch.object(broker, "dispatch") as dispatch,
        ):
            peer = sock.return_value.__enter__.return_value
            for uid in (0, 124):
                peer.getsockopt.return_value = struct.pack("3i", 55, uid, 123)
                broker.main()
            dispatch.assert_not_called()
            peer.sendall.assert_not_called()

    def test_rejects_unlisted_fields_and_identifier_formats_before_engine(self):
        bad = [
            {"action": "exec", "id": CID},
            {"action": "start", "id": "../docker.sock"},
            {"action": "run", "id": IMAGE, "name": "a", "Binds": ["/:/host"]},
            {"action": "run", "id": "latest", "name": "a"},
            {"action": "run", "id": IMAGE, "name": "a", "privileged": True},
            {"action": "run", "id": IMAGE, "name": "a", "memory_mb": True},
            {"action": "run", "id": IMAGE, "name": "a", "memory_mb": 129},
            {"action": "run", "id": IMAGE, "name": "a", "host_port": 8443, "container_port": 80},
            {"action": "run", "id": IMAGE, "name": "a", "container_port": 80},
            {"action": "run", "id": IMAGE, "name": "a", "command": '"oops'},
            {"action": "run", "id": IMAGE, "name": "a/b"},
            {"action": "remove-image", "id": CID},
            {"action": "list", "tab": "logs"},
            {"action": "volume-delete", "id": "v"},
        ]
        with patch.object(broker, "engine_request") as request:
            for item in bad:
                with self.subTest(item=item), self.assertRaises(broker.Rejected):
                    broker.dispatch(item)
            request.assert_not_called()
        with self.assertRaises(broker.Rejected):
            json.loads('{"action":"logs","action":"start"}', object_pairs_hook=broker.unique_fields)

    def test_run_json_keeps_command_in_container_no_host_mounts(self):
        with patch.object(broker, "bind_address", return_value="192.168.69.1"):
            name, config = broker.run_config(
                {
                    "name": "web",
                    "id": IMAGE,
                    "host_port": 8088,
                    "container_port": 80,
                    "command": "echo 'a b' ';' '$HOME'",
                }
            )
        self.assertEqual(name, "web")
        self.assertEqual(config["Cmd"], ["echo", "a b", ";", "$HOME"])
        host = config["HostConfig"]
        self.assertEqual(host["Memory"], 32 * 1024**2)
        self.assertEqual(host["MemorySwap"], host["Memory"])
        self.assertFalse(host["Privileged"])
        self.assertEqual(host["SecurityOpt"], ["no-new-privileges"])
        self.assertEqual(host["NetworkMode"], "bridge")
        self.assertEqual(host["PortBindings"]["80/tcp"], [{"HostIp": "192.168.69.1", "HostPort": "8088"}])
        self.assertNotIn("Binds", host)
        self.assertNotIn("Mounts", host)
        with patch.object(broker, "engine_request", side_effect=[ARM64, {"Id": CID}, None]) as api:
            self.assertEqual(broker.dispatch({"action": "run", "id": IMAGE, "name": "web"})["created_id"], CID)
            self.assertNotIn("Cmd", api.call_args_list[1].args[2])
            self.assertNotIn("PortBindings", api.call_args_list[1].args[2]["HostConfig"])

    def test_publish_address_only_comes_from_trusted_private_config(self):
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, {"CREDENTIALS_DIRECTORY": root}):
            target = Path(root) / "listen"
            for address, want in (
                ("192.168.69.1", "192.168.69.1"),
                ("0.0.0.0", "127.0.0.1"),
                ("100.64.0.1", "127.0.0.1"),
                ("8.8.8.8", "127.0.0.1"),
            ):
                target.write_text("192.168.68.1:8443\n" + address + ":8443\n127.0.0.1:8443\n")
                self.assertEqual(broker.bind_address(), want)

    def test_failed_start_cleanup_never_forces_running_container_or_removes_volumes(self):
        for status in ("created", "running"):
            with (
                self.subTest(status=status),
                patch.object(
                    broker,
                    "engine_request",
                    side_effect=[
                        ARM64,
                        {"Id": CID},
                        broker.Rejected("启动失败"),
                        {"State": {"Status": status}},
                        None,
                    ],
                ) as engine,
            ):
                with self.assertRaisesRegex(broker.Rejected, "启动失败"):
                    broker.dispatch({"action": "run", "id": IMAGE, "name": "tiny"})
                if status == "created":
                    engine.assert_called_with("DELETE", PATH + "?force=0&v=0")
                else:
                    self.assertEqual(engine.call_count, 4)

    def test_incompatible_local_image_is_rejected_before_creating_any_container(self):
        for image in ({"Os": "linux", "Architecture": "amd64"}, {"Os": "windows", "Architecture": "arm64"}):
            with patch.object(broker, "engine_request", return_value=image) as api:
                with self.assertRaisesRegex(broker.Rejected, "linux/arm64"):
                    broker.dispatch({"action": "run", "name": "web", "id": IMAGE})
                api.assert_called_once_with("GET", "/images/" + IMAGE + "/json")

    def test_load_header_and_archive_use_one_buffer_and_reject_invalid_sizes(self):
        data = b"test\x00archive\n"
        stream = io.BufferedReader(
            io.BytesIO(json.dumps({"action": "load", "size": len(data)}).encode() + b"\n" + data)
        )
        stdin = SimpleNamespace(buffer=stream)
        loads = []

        def receive(size, body, conn_class):
            loads.append((body.read(size), conn_class))

        helper = SimpleNamespace(load_image=receive)
        with (
            patch.object(broker.socket, "SO_PEERCRED", 17, create=True),
            patch.object(broker.socket, "socket") as sock,
            patch.object(broker.sys, "stdin", stdin),
            patch.object(broker.pwd, "getpwnam", return_value=SimpleNamespace(pw_uid=123)),
            patch.dict(broker.sys.modules, {"docker_pull": helper}),
        ):
            conn = sock.return_value.__enter__.return_value
            conn.getsockopt.return_value = struct.pack("3i", 1234, 123, 12)
            broker.main()
            self.assertEqual(loads, [(data, broker.DockerConnection)])
            self.assertTrue(json.loads(conn.sendall.call_args.args[0])["ok"])
        for bad in (True, 0, -1, 512 * 1024**2 + 1):
            with self.assertRaises(broker.Rejected):
                broker.dispatch({"action": "load", "size": bad}, stream)

    def test_delete_checks_state_and_preserves_volumes_and_parent_images(self):
        for status in ("running", "paused", "restarting"):
            with patch.object(broker, "engine_request", return_value={"State": {"Status": status}}) as api:
                with self.assertRaises(broker.Rejected):
                    broker.dispatch({"action": "remove", "id": CID})
                api.assert_called_once()
        with patch.object(broker, "engine_request", side_effect=[{"State": {"Status": "exited"}}, None]) as api:
            broker.dispatch({"action": "remove", "id": CID})
            api.assert_called_with("DELETE", PATH + "?force=0&v=0")
        with patch.object(broker, "engine_request", return_value=[{"ImageID": IMAGE}]) as api:
            with self.assertRaises(broker.Rejected):
                broker.dispatch({"action": "remove-image", "id": IMAGE})
            api.assert_called_once_with("GET", "/containers/json?all=1")
        with patch.object(broker, "engine_request", side_effect=[[], None]) as api:
            broker.dispatch({"action": "remove-image", "id": IMAGE})
            api.assert_called_with("DELETE", "/images/" + IMAGE + "?force=0&noprune=1")

    def test_detail_projects_allowlisted_fields_and_calculates_working_set_and_cpu(self):
        inspect = {
            "Id": CID,
            "Name": "/web",
            "Config": {"Env": ["SECRET=private"], "Image": "web:1"},
            "State": {
                "Status": "running",
                "Running": True,
                "Health": {"Status": "healthy", "Log": [{"Output": "private"}]},
            },
            "HostConfig": {"Memory": 32000, "Binds": ["/private"]},
        }
        stat = {
            "cpu_stats": {"system_cpu_usage": 120, "online_cpus": 4, "cpu_usage": {"total_usage": 12}},
            "precpu_stats": {"system_cpu_usage": 100, "cpu_usage": {"total_usage": 10}},
            "memory_stats": {"limit": 32000, "usage": 7000, "stats": {"inactive_file": 2500}},
            "pids_stats": {"current": 3},
        }
        with patch.object(broker, "engine_request", side_effect=[inspect, stat]) as api:
            detail = broker.dispatch({"action": "detail", "id": CID})["detail"]
            self.assertEqual(
                detail["stats"],
                {
                    "available": True,
                    "memory_bytes": 4500,
                    "memory_limit_bytes": 32000,
                    "pids": 3,
                    "cpu_percent": 40.0,
                },
            )
            self.assertEqual(detail["health"], "healthy")
            self.assertNotIn("private", json.dumps(detail))
            self.assertEqual(
                api.call_args_list, [call("GET", PATH + "/json"), call("GET", PATH + "/stats?stream=false")]
            )

    def test_logs_tty_and_framing_and_output_limits(self):
        def frame(channel, payload):
            return struct.pack(">B3xI", channel, len(payload)) + payload

        data = frame(1, b"out\n") + frame(2, b"err\n")
        self.assertEqual(broker.decode_logs(data, False), "out\nerr")
        self.assertEqual(broker.decode_logs(b"raw\n", True), "raw")
        for tty in (False, True):
            huge = ("X123456789\n" * 8000).encode()
            result = broker.decode_logs((huge if tty else frame(1, huge))[: broker.MAX_LOG * 3 + 1], tty)
            self.assertLessEqual(len(result.encode()), broker.MAX_LOG)
            self.assertTrue(result.endswith("[日志已截断]"))
        with self.assertRaises(broker.Rejected):
            broker.decode_logs(data[:-1], False)

    def test_container_list_resolves_all_digest_names_with_one_image_lookup(self):
        other = "f" * 64
        rows = [
            {"Id": CID, "Image": IMAGE, "ImageID": IMAGE},
            {"Id": CID, "Image": other, "ImageID": "sha256:" + other},
            {"Id": CID, "Image": "app:pinned", "ImageID": IMAGE},
        ]
        images = [
            {"Id": IMAGE, "RepoTags": ["busybox:stable-musl", "busybox:musl"]},
            {"Id": "sha256:" + other, "RepoTags": ["<none>:<none>"]},
        ]
        with (
            patch.object(broker, "engine_summary", return_value={}),
            patch.object(broker, "engine_request", side_effect=[rows, images, {"Volumes": []}]) as api,
        ):
            result = broker.inventory(None)
            self.assertEqual(
                [c["image"] for c in result["containers"]],
                ["busybox:stable-musl", "sha256:" + other[:12], "app:pinned"],
            )
            self.assertEqual(api.call_args_list.count(call("GET", "/images/json")), 1)
        with (
            patch.object(broker, "engine_summary", return_value={}),
            patch.object(broker, "engine_request", return_value=[rows[-1]]) as api,
        ):
            self.assertEqual(broker.inventory("containers")["containers"][0]["image"], "app:pinned")
            api.assert_called_once_with("GET", "/containers/json?all=1")

    def test_container_detail_looks_up_only_its_immutable_image(self):
        bare = "c" * 64
        inspect = {
            "Id": CID,
            "Name": "/web",
            "Config": {"Image": bare},
            "Image": IMAGE,
            "State": {"Status": "exited", "Running": False},
        }
        for image, expected in (
            ({"RepoTags": ["busybox:stable-musl"]}, "busybox:stable-musl"),
            ({"RepoTags": []}, IMAGE[:19]),
            (broker.Rejected("gone"), IMAGE[:19]),
        ):
            with patch.object(broker, "engine_request", side_effect=[inspect, image]) as api:
                self.assertEqual(broker.inspect_detail(PATH)["image"], expected)
                self.assertEqual(
                    api.call_args_list, [call("GET", PATH + "/json"), call("GET", "/images/" + IMAGE + "/json")]
                )

    def test_tab_volume_skips_container_and_image_queries(self):
        with (
            patch.object(broker, "engine_summary", return_value={}),
            patch.object(
                broker,
                "engine_request",
                return_value={"Volumes": [{"Name": "v", "Driver": "local", "Mountpoint": "/private"}]},
            ) as api,
        ):
            res = broker.dispatch({"action": "list", "tab": "volumes"})
            self.assertEqual(res, {"ok": True, "engine": {}, "volumes": [{"name": "v", "driver": "local"}]})
            api.assert_called_once_with("GET", "/volumes")


if __name__ == "__main__":
    unittest.main()
