"""Synthetic exports use the envelope observed via `amp threads export`.

No real recording is stored here. These tests guard diagnostic output, not
lossless capture, live authorization, or the behavior of the Amp service.
"""

from contextlib import redirect_stdout
import copy
import io
import json
import subprocess
import unittest
from unittest import mock

import amp_capture_probe as probe


THREAD = "T-00000000-0000-0000-0000-000000000001"
PRIVATE = "PRIVATE-CONTENT-MUST-NOT-APPEAR"


def export():
    return {
        "id": THREAD, "v": 654, "title": PRIVATE, "creatorUserID": PRIVATE,
        "updatedAt": "2026-12-25T12:00:00Z",
        "meta": {"deleted": False, "lastKnownAgentState": {"state": "idle"},
                 "spaceID": PRIVATE, PRIVATE: PRIVATE},
        "messages": [
            {"role": "user", "messageId": 1, "protocolMessageID": "m-user",
             "protocolMessageVersion": 1, "createdAt": "2026-12-25T12:00:00Z",
             "content": [{"type": "text", "text": PRIVATE},
                         {"type": "image", "source": PRIVATE, "sourcePath": PRIVATE}]},
            {"role": "assistant", "messageId": 2, "protocolMessageID": "m-assistant",
             "protocolMessageVersion": 3, "createdAt": "2026-12-25T12:01:00Z",
             "content": [{"type": "thinking", "thinking": PRIVATE},
                         {"type": "tool_use", "id": "call-1", "name": PRIVATE,
                          "input": {"token": PRIVATE}},
                         {"type": "tool_result", "toolUseID": "call-1",
                          "run": {"output": PRIVATE}},
                         {"type": PRIVATE, PRIVATE: PRIVATE}]},
        ],
    }


class Probe(unittest.TestCase):
    def run_probe(self, responses, *extra):
        out = io.StringIO()
        with mock.patch.object(probe.subprocess, "run", side_effect=responses) as run:
            with redirect_stdout(out):
                code = probe.main(["--thread", THREAD, *extra])
        text = out.getvalue()
        self.assertNotIn(PRIVATE, text)
        self.assertNotIn(THREAD, text)
        for call in run.call_args_list:
            self.assertEqual(["amp", "threads", "export", THREAD], call.args[0])
        return code, json.loads(text)

    def reply(self, data):
        return subprocess.CompletedProcess([], 0, json.dumps(data).encode(), PRIVATE.encode())

    # Failure prevented: diagnostics exporting content or arbitrary source keys.
    def test_output_is_only_the_promised_structural_evidence(self):
        code, result = self.run_probe([self.reply(export())])
        self.assertEqual(0, code)
        self.assertEqual({"schema_version": 1, "samples": [{
            "sample": 1, "status": "ok", "observed": {
                "messages": 2, "messages_with_identity": 2, "unique_identities": 2,
                "duplicate_identities": 0, "messages_with_created_at_string": 2,
                "identities_with_version": 2,
                "roles": {"user": 1, "assistant": 1, "system": 0, "tool": 0, "other": 0},
                "blocks": {"text": 1, "tool_use": 1, "tool_result": 1, "image": 1,
                           "audio": 0, "video": 0, "file": 0, "other": 1},
                "excluded_private_blocks": 1,
                "relationship_fields_present": {"parentThreadID": False, "parentThreadId": False,
                                                "forkedFromThreadID": False, "spaceID": True,
                                                "spaceId": False},
                "lifecycle_fields_present": {"deleted": True, "lastKnownAgentState": True,
                                             "updatedAt": True},
            },
        }]}, result)

    # Failure prevented: reordered messages, edits, and additions all reading as duplicates.
    def test_repeat_distinguishes_add_remove_and_version_change(self):
        before = export()
        after = copy.deepcopy(before)
        after["messages"] = [after["messages"][1], {
            "role": "user", "messageId": 3, "protocolMessageID": "m-new", "content": [],
        }]
        after["messages"][0]["protocolMessageVersion"] = 4
        code, result = self.run_probe([self.reply(before), self.reply(after)], "--repeat")
        self.assertEqual(0, code)
        self.assertEqual({"shared": 1, "added": 1, "removed": 1, "comparable_versions": 1,
                          "versions_changed": 1},
                         result["samples"][0]["repeat"]["identity_comparison"])

    # Failure prevented: missing or duplicate IDs falsely proving stable identity.
    def test_incomplete_identity_does_not_claim_a_repeat_comparison(self):
        for mode in ("missing", "duplicate", "fallback"):
            with self.subTest(mode=mode):
                data = export()
                if mode == "missing":
                    data["messages"][0].pop("protocolMessageID")
                    data["messages"][0].pop("messageId")
                elif mode == "duplicate":
                    data["messages"][1]["protocolMessageID"] = "m-user"
                else:
                    for message in data["messages"]:
                        message.pop("protocolMessageID")
                code, result = self.run_probe([self.reply(data), self.reply(data)], "--repeat")
                self.assertEqual(0, code)
                comparison = result["samples"][0]["repeat"]["identity_comparison"]
                if mode == "fallback":
                    self.assertEqual({"shared": 2, "added": 0, "removed": 0,
                                      "comparable_versions": 2, "versions_changed": 0}, comparison)
                else:
                    self.assertEqual("incomplete_or_duplicate", comparison)

    # Failure prevented: unreadable exports reported as a healthy empty thread.
    def test_failures_are_nonzero_and_never_echo_process_diagnostics(self):
        bad_identity = export()
        bad_identity["id"] = "T-00000000-0000-0000-0000-000000000002"
        bad_messages = export()
        bad_messages["messages"][0]["content"] = PRIVATE
        bad_block = export()
        bad_block["messages"][0]["content"][0] = {"text": PRIVATE}
        cases = [
            (FileNotFoundError(PRIVATE), "amp_unavailable"),
            (subprocess.TimeoutExpired(PRIVATE, 60, output=PRIVATE), "export_timeout"),
            (OSError(PRIVATE), "export_unavailable"),
            (subprocess.CompletedProcess([], 1, PRIVATE, PRIVATE), "export_failed"),
            (subprocess.CompletedProcess([], 0, PRIVATE.encode(), b""), "unsupported_export"),
            (self.reply(bad_identity), "identity_mismatch"),
            (self.reply({"messages": []}), "unsupported_export"),
            (self.reply(bad_messages), "unsupported_export"),
            (self.reply(bad_block), "unsupported_export"),
        ]
        for reply, status in cases:
            with self.subTest(status=status):
                code, result = self.run_probe([reply])
                self.assertEqual(1, code)
                self.assertEqual([{"sample": 1, "status": status}], result["samples"])

    def test_second_export_failure_preserves_first_observation(self):
        code, result = self.run_probe([self.reply(export()), FileNotFoundError(PRIVATE)], "--repeat")
        self.assertEqual(1, code)
        self.assertEqual(2, result["samples"][0]["observed"]["messages"])
        self.assertEqual({"status": "amp_unavailable"}, result["samples"][0]["repeat"])

    # Failure prevented: one inaccessible thread hiding later readable samples.
    def test_one_failed_sample_does_not_skip_the_next(self):
        code, result = self.run_probe([FileNotFoundError(PRIVATE), self.reply(export())],
                                      "--thread", THREAD)
        self.assertEqual(1, code)
        self.assertEqual({"sample": 1, "status": "amp_unavailable"}, result["samples"][0])
        self.assertEqual(2, result["samples"][1]["sample"])
        self.assertEqual("ok", result["samples"][1]["status"])


if __name__ == "__main__":
    unittest.main()
