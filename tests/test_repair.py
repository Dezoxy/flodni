"""Opt-in repair runner against a scripted Docker CLI."""

import contextlib
import io
import json
import unittest
from pathlib import Path
from unittest.mock import patch

from e2e import repair

HASH = "abcdef01" * 5
FAILURE = json.dumps({"msg": "[HashFail] piece failed its hash: dropped 0 RAM chunks",
                      "hash": HASH[:8], "file_id": 1, "lo": 0, "hi": 1048576,
                      "first_pass": True})


def metrics(head=0):
    return "\n".join([
        'flodni_warm_fills_total{trigger="add",outcome="warmed"} 1',
        'flodni_warmup_files{window="head"} 1',
        *[f'flodni_read_bytes_total{{source="{s}"}} {head if s == "warmup_head" else 0}'
          for s in ("warmup_head", "warmup_tail", "racache_hit", "fetch_block")],
    ])


class Repair(unittest.TestCase):
    def setUp(self):
        self.stages = []
        self.reads = iter(["original", "modified"])
        self.samples = iter([metrics(), metrics(), metrics(4194304), metrics(), metrics(4194304)])
        self.failure = None
        self.volumes = iter(["c" * 64, "d" * 64])
        self.ips = "172.20.0.2\n172.20.0.3"

    def fake(self, stage, *args, **kwargs):
        self.stages.append(stage)
        if stage == self.failure:
            raise repair.cap.Failure(stage)
        if stage == "volume":
            return next(self.volumes)
        if stage == "source addresses":
            return self.ips
        if stage == "config":
            config = json.loads(Path(args[1]).read_text())
            self.assertTrue(config["warm_on_add"])
            self.assertFalse(config["pump_on_open"] or config["telemetry"])
            self.assertEqual(config["warmup_head_size_mb"], 4)
        if stage == "network":
            self.assertIn("--internal", args)
        if args[0] == "create":
            self.assertIn("--pull=never", args)
            self.assertFalse(any(arg.startswith("/") and ":/" in arg for arg in args))
            self.assertNotIn("-p", args)
        if stage == "failure log":
            return "sensitive\n" + FAILURE
        if stage == "fixture":
            return HASH
        if stage == "metrics":
            return next(self.samples)
        if stage == "offline read":
            return next(self.reads)
        if stage == "offline":
            return "false\nfalse"
        if stage == "stopped":
            return "false 0"
        if stage == "mutation result":
            return "0"
        if stage == "alive":
            return "true\ntrue"
        return ""

    def execute(self, *options):
        output = io.StringIO()
        with (patch.object(repair.cap, "docker", self.fake),
              contextlib.redirect_stdout(output), contextlib.redirect_stderr(output)):
            code = repair.main([*options, "core", "seeder"])
        text = output.getvalue()
        self.assertNotIn("sensitive", text)
        self.assertNotIn(HASH, text)
        self.assertIn("list container", self.stages)
        self.assertIn("list volume", self.stages)
        self.assertIn("list network", self.stages)
        return code, text

    def test_orders_repair_and_flags_served_change(self):
        code, text = self.execute()
        self.assertNotEqual(code, 0)
        self.assertIn("served_modified", text)
        self.assertIn("repair_verified", text)
        self.assertNotIn('"event": "complete"', text)
        self.assertNotIn("repair_only_complete", text)
        self.assertEqual(self.stages.count("offline read"), 2)
        ordered = ["failure log", "start good", "metrics", "stop seeders", "stop core",
                   "restart", "offline read", "mutate", "mutation result"]
        self.assertEqual(sorted(ordered, key=self.stages.index), ordered)

    def test_repair_only_stops_after_first_offline_read(self):
        code, text = self.execute("--repair-only")
        self.assertEqual(code, 0)
        events = [json.loads(line) for line in text.splitlines()]
        self.assertEqual(
            [e["event"] for e in events],
            ["hash_failed", "repair_verified", "repair_only_complete"],
        )
        self.assertEqual(events[-1], {"event": "repair_only_complete"})
        self.assertEqual(self.stages.count("restart"), 1)
        self.assertEqual(self.stages.count("offline read"), 1)
        self.assertNotIn("change create", self.stages)
        self.assertNotIn("mutate", self.stages)

    def test_repair_only_requires_verification_and_cleanup(self):
        for stage in ("offline read", "list network"):
            with self.subTest(stage=stage):
                self.setUp()
                self.failure = stage
                code, text = self.execute("--repair-only")
                self.assertEqual(code, 1)
                self.assertNotIn("complete", text)
                self.assertNotIn("change create", self.stages)

    def test_repair_only_requires_explicit_flag(self):
        with (
            self.assertRaises(SystemExit) as exc,
            contextlib.redirect_stderr(io.StringIO()),
            patch.object(repair, "run") as run,
        ):
            repair.main(["--repair", "core", "seeder"])
        self.assertEqual(exc.exception.code, 2)
        run.assert_not_called()

    def test_repair_must_pass_before_mutation(self):
        for result in ("modified", "different", "short", "read_error", "sensitive"):
            with self.subTest(result=result):
                self.setUp()
                self.reads = iter([result])
                code, text = self.execute()
                self.assertNotEqual(code, 0)
                self.assertNotIn("repair_verified", text)
                self.assertNotIn("mutate", self.stages)

    def test_cleanup_on_failure(self):
        for stage in ("network", "failure log", "stop seeders", "restart", "mutation result"):
            with self.subTest(stage=stage):
                self.setUp()
                self.failure = stage
                code, _ = self.execute()
                self.assertNotEqual(code, 0)
                if stage == "failure log":
                    self.assertNotIn("start good", self.stages)

    def test_hash_failure_requires_fixture_piece_and_first_pass(self):
        self.assertTrue(repair.failed_piece(FAILURE, HASH))
        for bad in (FAILURE.replace("true", "false"),
                    FAILURE.replace('"file_id": 1', '"file_id": 2'), FAILURE.replace("1048576", "1024"),
                    FAILURE.replace("abcdef01", "aaaaaaaa"), FAILURE.replace("[HashFail]", "")):
            self.assertFalse(repair.failed_piece(bad, HASH))

    def test_rejects_missing_or_mixed_ssd_evidence(self):
        valid = metrics(4194304)
        for bad in (valid.replace("4194304", "4194303"), valid.replace('fetch_block"} 0', 'fetch_block"} 1'),
                    valid.replace("racache_hit", "other"), valid + "\n" + valid):
            with self.subTest(evidence=bad):
                self.setUp()
                self.samples = iter([metrics(), metrics(), bad])
                code, _ = self.execute()
                self.assertNotEqual(code, 0)
                self.assertNotIn("mutate", self.stages)

    def test_isolation(self):
        for addresses in ("172.20.0.2\n172.20.0.2", "8.8.8.8\n172.20.0.3", "172.20.0.2"):
            with self.subTest(addresses=addresses):
                self.setUp()
                self.ips = addresses
                code, _ = self.execute()
                self.assertNotEqual(code, 0)
                self.assertNotIn("good upload", self.stages)
        for volume in ("/tmp", "c" * 64):
            with self.subTest(volume=volume):
                self.setUp()
                self.volumes = iter(["c" * 64, volume])
                code, _ = self.execute()
                self.assertNotEqual(code, 0)
                self.assertNotIn("core create", self.stages)

    def test_full_correct_observation(self):
        self.reads = iter(["original", "original"])
        code, text = self.execute()
        self.assertEqual(code, 0)
        self.assertIn("served_original", text)
        self.assertIn('"event": "complete"', text)
