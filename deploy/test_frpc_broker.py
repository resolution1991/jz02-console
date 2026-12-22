import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import frpc_broker as broker
import frpc_run


class SakuraBrokerTests(unittest.TestCase):
    def test_config_lifecycle_and_access_token_visibility(self):
        token = "fixtureUser123456789"
        with tempfile.TemporaryDirectory() as name:
            state = Path(name)
            config = state / "client.env"
            with (
                patch.multiple(broker, STATE=state, CONFIG=config),
                patch.object(broker, "active_state", return_value="inactive") as active,
                patch.object(broker, "boot_enabled", return_value=False) as enabled,
                patch.object(broker, "client_version", return_value="test"),
                patch.object(broker, "control") as control,
            ):
                for action in ("start", "enable"):
                    with self.subTest(action=action), self.assertRaises(broker.Rejected):
                        broker.dispatch({"action": action})
                control.assert_not_called()
                saved = broker.dispatch({"action": "save", "token": token, "tunnel_ids": "23,45"})
                self.assertTrue(saved["configured"])
                self.assertEqual(saved["tunnel_ids"], "23,45")
                self.assertNotIn(token, json.dumps(saved))
                self.assertEqual(config.stat().st_mode & 0o777, 0o600)
                broker.dispatch({"action": "save", "tunnel_ids": "45"})
                self.assertEqual(broker.read_config(), (token, "45"))
                with self.assertRaises(broker.Rejected):
                    broker.dispatch({"action": "save", "token": "anotherToken12345678", "tunnel_ids": "9,9"})
                self.assertEqual(broker.read_config(), (token, "45"))
                active.return_value = "active"
                with self.assertRaises(broker.Rejected):
                    broker.dispatch({"action": "clear"})
                active.return_value = "inactive"
                enabled.return_value = True
                with self.assertRaises(broker.Rejected):
                    broker.dispatch({"action": "clear"})
                enabled.return_value = False
                result = broker.dispatch({"action": "clear"})
                self.assertFalse(result["configured"])
                self.assertEqual(broker.read_config(), ("", ""))

    def test_stdout_redaction_precedes_journald_and_handles_oversized_lines(self):
        token = b"fixtureUser123456789"
        # This oversized record splits the raw token across the reader's chunks.
        records = b"first " + token + b"\n" + b"x" * 4090 + token + b"\nlast message\n"
        output = io.BytesIO()
        frpc_run.forward(io.BytesIO(records), output, token)
        result = output.getvalue()
        self.assertNotIn(token, result)
        self.assertNotIn(b"x" * 10, result)
        self.assertIn(b"last message", result)
        self.assertIn(b"[redacted]", result)
