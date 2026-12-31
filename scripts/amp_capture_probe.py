#!/usr/bin/env python3
"""Read explicit Amp exports and emit structural evidence, never session content.

This is a diagnostic, not a recorder, importer, or live-upload health check.
Raw exports stay in memory; only fixed counters and presence flags reach stdout.
"""

import argparse
from collections import Counter
import json
import re
import subprocess


THREAD_ID = re.compile(r"T-[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}")
ROLES = ("user", "assistant", "system", "tool")
BLOCKS = ("text", "tool_use", "tool_result", "image", "audio", "video", "file")
RELATIONSHIPS = ("parentThreadID", "parentThreadId", "forkedFromThreadID", "spaceID", "spaceId")


class ExportIdentityMismatch(ValueError):
    """A recognized export belongs to a different thread."""


def inspect_export(raw, thread_id):
    data = json.loads(raw)
    if not isinstance(data, dict) or not isinstance(data.get("id"), str):
        raise ValueError("unsupported export envelope")
    if data["id"] != thread_id:
        raise ExportIdentityMismatch("unexpected export identity")
    messages, meta = data.get("messages"), data.get("meta", {})
    if not isinstance(messages, list) or not isinstance(meta, dict):
        raise ValueError("unsupported export envelope")

    roles, blocks = Counter(), Counter()
    identities, versions = [], {}
    timestamps = private = 0
    for message in messages:
        if not isinstance(message, dict) or not isinstance(message.get("content"), list):
            raise ValueError("unsupported message envelope")
        role = message.get("role")
        roles[role if isinstance(role, str) and role in ROLES else "other"] += 1
        timestamps += isinstance(message.get("createdAt"), str) and bool(message["createdAt"])
        protocol_id, message_id = message.get("protocolMessageID"), message.get("messageId")
        identity = None
        if isinstance(protocol_id, str) and protocol_id:
            identity = ("protocol", protocol_id)
        elif type(message_id) is int:
            identity = ("message", message_id)
        if identity is not None:
            identities.append(identity)
            version = message.get("protocolMessageVersion")
            if type(version) is int:
                versions[identity] = version
        for block in message["content"]:
            if not isinstance(block, dict) or not isinstance(block.get("type"), str):
                raise ValueError("unsupported block envelope")
            kind = block["type"]
            # Never inspect payloads, including unknown future private block types.
            if kind in ("thinking", "reasoning", "redacted_thinking"):
                private += 1
            else:
                blocks[kind if kind in BLOCKS else "other"] += 1

    unique = set(identities)
    observed = {
        "messages": len(messages),
        "messages_with_identity": len(identities),
        "unique_identities": len(unique),
        "duplicate_identities": len(identities) - len(unique),
        "messages_with_created_at_string": timestamps,
        "identities_with_version": len(versions),
        "roles": {key: roles[key] for key in (*ROLES, "other")},
        "blocks": {key: blocks[key] for key in (*BLOCKS, "other")},
        "excluded_private_blocks": private,
        "relationship_fields_present": {
            key: key in data or key in meta for key in RELATIONSHIPS
        },
        "lifecycle_fields_present": {
            "deleted": "deleted" in meta,
            "lastKnownAgentState": "lastKnownAgentState" in meta,
            "updatedAt": "updatedAt" in data,
        },
    }
    return observed, unique, versions


def read_export(thread_id):
    try:
        # Bound an unavailable service; never forward stderr or exception text,
        # which can include credentials, titles, paths, or the export itself.
        result = subprocess.run(
            ["amp", "threads", "export", thread_id],
            capture_output=True, timeout=60, check=False,
        )
    except FileNotFoundError:
        return "amp_unavailable", None
    except subprocess.TimeoutExpired:
        return "export_timeout", None
    except OSError:
        return "export_unavailable", None
    if result.returncode:
        return "export_failed", None
    try:
        return "ok", inspect_export(result.stdout, thread_id)
    except ExportIdentityMismatch:
        return "identity_mismatch", None
    except (ValueError, UnicodeError, RecursionError):
        return "unsupported_export", None


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--thread", action="append", required=True,
                        help="explicit authorized thread ID; repeat for multiple samples")
    parser.add_argument("--repeat", action="store_true",
                        help="export twice immediately; does not measure update latency")
    args = parser.parse_args(argv)
    if any(not THREAD_ID.fullmatch(tid) for tid in args.thread):
        parser.error("each --thread must be an Amp T-UUID identifier")

    samples, failed = [], False
    for index, thread_id in enumerate(args.thread, 1):
        status, first = read_export(thread_id)
        sample = {"sample": index, "status": status}
        failed |= status != "ok"
        if first is not None:
            observed, identities, versions = first
            sample["observed"] = observed
            if args.repeat:
                status, second = read_export(thread_id)
                sample["repeat"] = {"status": status}
                failed |= status != "ok"
                if second is not None:
                    later, later_ids, later_versions = second
                    sample["repeat"]["observed"] = later
                    complete = all(
                        item["messages"] == item["unique_identities"]
                        for item in (observed, later)
                    )
                    if complete:
                        shared = identities & later_ids
                        comparable = shared & versions.keys() & later_versions.keys()
                        sample["repeat"]["identity_comparison"] = {
                            "shared": len(shared),
                            "added": len(later_ids - identities),
                            "removed": len(identities - later_ids),
                            "comparable_versions": len(comparable),
                            "versions_changed": sum(versions[key] != later_versions[key]
                                                    for key in comparable),
                        }
                    else:
                        sample["repeat"]["identity_comparison"] = "incomplete_or_duplicate"
        samples.append(sample)
    print(json.dumps({"schema_version": 1, "samples": samples}, indent=2))
    return int(failed)


if __name__ == "__main__":
    raise SystemExit(main())
