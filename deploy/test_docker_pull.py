import hashlib
import io
import json
import tarfile
import unittest
from contextlib import nullcontext
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit

import docker_pull as transfer


def response(record):
    data = io.BytesIO(json.dumps(record).encode() + b"\n")
    data.status = 200
    return data


class TransferTests(unittest.TestCase):
    def test_pull_registry_is_fixed_and_platform_explicit(self):
        conn = Mock()
        conn.getresponse.return_value = response(
            {"status": "Status: Image is up to date"}
        )
        with (
            patch.object(transfer, "transfer", return_value=nullcontext(conn)),
            patch.object(transfer, "check_storage"),
        ):
            transfer.pull_image("docker.io/busybox:stable-musl", Mock())
        method, target = conn.request.call_args.args
        self.assertEqual(method, "POST")
        self.assertEqual(
            parse_qs(urlsplit(target).query),
            {
                "fromImage": ["docker.io/library/busybox"],
                "tag": ["stable-musl"],
                "platform": ["linux/arm64"],
            },
        )
        digest = "sha256:" + "a" * 64
        self.assertEqual(transfer.pull_parameters("org/image@" + digest)["tag"], digest)
        for invalid in [
            "https://example.com/a",
            "127.0.0.1:5000/image",
            "other.test/abc",
            "a/../../b",
            "a b",
        ]:
            with self.subTest(reference=invalid), self.assertRaises(ValueError):
                transfer.pull_parameters(invalid)

    def test_error_and_unfinished_stream_never_report_success(self):
        for record in [
            {"errorDetail": {"message": "no space left on device"}},
            {"status": "Extracting"},
        ]:
            with self.subTest(record=record), self.assertRaises(RuntimeError):
                transfer.read_result(response(record), importing=False)

    def test_archive_forwarding_is_bounded_and_complete(self):
        archive = io.BytesIO()
        with tarfile.open(fileobj=archive, mode="w") as tar:
            entry = tarfile.TarInfo("archive-member")
            entry.size = 155000
            tar.addfile(entry, io.BytesIO(b"x" * entry.size))
        data = archive.getvalue()
        conn = Mock()
        conn.getresponse.return_value = response(
            {"stream": "Loaded image: example:test\n"}
        )
        with (
            patch.object(transfer, "transfer", return_value=nullcontext(conn)),
            patch.object(transfer, "check_storage"),
        ):
            transfer.load_image(len(data), io.BytesIO(data), Mock())
            blocks = [call.args[0] for call in conn.send.call_args_list]
            self.assertLessEqual(max(map(len, blocks)), 65536)
            self.assertEqual(
                hashlib.sha256(b"".join(blocks)).digest(), hashlib.sha256(data).digest()
            )
            with self.assertRaisesRegex(ValueError, "上传未完成"):
                transfer.load_image(len(data), io.BytesIO(data[:-17]), Mock())
            with self.assertRaisesRegex(ValueError, "未压缩 TAR"):
                transfer.load_image(1024, io.BytesIO(b"!" * 1024), Mock())
