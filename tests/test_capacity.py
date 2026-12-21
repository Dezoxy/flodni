"""The opt-in capacity runner, with a scripted Docker CLI and synthetic samples."""

import contextlib
import io
import json
import subprocess
import unittest
from pathlib import Path
from unittest.mock import patch

from e2e import capacity as cap


def sample(case="baseline"):
    return {
        "case": case,
        "hold_ms": 2001 if case == "outage" else 0.1,
        "viewers": [
            {
                "id": viewer, "bytes": 192 * 131072, "first_ms": 20,
                "seek_ms": 2002 if viewer == "D" else 0, "p95_ms": 10,
                "p99_ms": 30, "mbps": 24.7, "stalls": 0, "max_gap_ms": 60,
                "during_hold": 2 if case == "outage" and viewer != "D" else 0,
            }
            for viewer in "ABCD"
        ],
    }


class Results(unittest.TestCase):
    def test_compare_per_viewer_without_timing_gate(self):
        base, outage = sample(), sample("outage")
        base["viewers"][0]["p95_ms"] = 0
        outage["viewers"][1]["p95_ms"] = 12
        outage["viewers"].reverse()
        rows = cap.compare(cap.validate(base, "baseline"), cap.validate(outage, "outage"))
        self.assertEqual([r["id"] for r in rows], list("ABC"))
        self.assertIsNone(rows[0]["p95_ratio"])
        self.assertIsNone(rows[0]["below_target"])
        self.assertEqual(rows[1]["p95_ratio"], 1.2)
        self.assertFalse(rows[1]["below_target"])
        self.assertTrue(rows[2]["below_target"])

    def test_bad_evidence(self):
        for key, value in [
            ("id", "D"), ("bytes", 192 * 131072 - 1), ("mbps", 0),
            ("stalls", True), ("p95_ms", 31), ("first_ms", float("nan")),
            ("p99_ms", float("inf")), ("during_hold", 0), ("during_hold", 1), ("during_hold", 193),
        ]:
            with self.subTest(key=key):
                result = sample("outage")
                result["viewers"][0][key] = value
                with self.assertRaises(cap.Failure):
                    cap.validate(result, "outage")
        for change in (
            lambda r: r["viewers"].pop(),
            lambda r: r.update(hold_ms=1),
            lambda r: r.update(case="baseline"),
            lambda r: r["viewers"][1].pop("p99_ms"),
            lambda r: r["viewers"][3].update(seek_ms=0),
            lambda r: r["viewers"][3].update(seek_ms=100),
            lambda r: r["viewers"][3].update(during_hold=1),
        ):
            result = sample("outage")
            change(result)
            with self.assertRaises(cap.Failure):
                cap.validate(result, "outage")

    def test_memory_requires_each_holder_exactly_once(self):
        lines = ['VmRSS: 10 kB', 'VmHWM: 20 kB']
        lines.extend(f'flodni_cache_buffer_bytes{{holder="{h}"}} 5' for h in cap.HOLDERS)
        stats = cap.memory("\n".join(lines))
        self.assertEqual(stats["buffer_bytes"], 50)
        self.assertEqual(stats["peak_rss_bytes"], 20 * 1024)
        self.assertEqual(stats["rss_bytes"], 10 * 1024)
        for bad in (lines[1:], lines[:-1], lines + lines[-1:]):
            with self.assertRaises(cap.Failure):
                cap.memory("\n".join(bad))


class Runner(unittest.TestCase):
    def setUp(self):
        self.commands = []
        self.failure = None

    def fake(self, stage, *args, **kwargs):
        self.commands.append(args)
        if stage == self.failure:
            raise cap.Failure(stage)
        if stage == "environment":
            return "aarch64 6 6200000000"
        if stage == "config":
            config = json.loads(Path(args[1]).read_text())
            self.assertTrue(config["pump_on_open"])
            self.assertFalse(config["warm_on_add"] or config["telemetry"])
            self.assertEqual(config["read_ahead_budget_mb"], 64)
        if stage == "alive":
            return "true\ntrue"
        if stage == "ready":
            return "ready"
        if stage == "read":
            case = next(v for v in args if v.startswith("CAPACITY_CASE=")).split("=")[1]
            data = sample(case)
            data["viewers"][0]["secret"] = "private-fixture"
            return json.dumps(data)
        if stage == "memory":
            return "VmRSS: 1 kB\nVmHWM: 2 kB\n" + "\n".join(
                f'flodni_cache_buffer_bytes{{holder="{h}"}} 1' for h in cap.HOLDERS
            )
        if "ls" in args:
            return "owned"
        return "fixture"

    def run_mock(self, pairs=1):
        output = io.StringIO()
        with patch.object(cap, "docker", self.fake), contextlib.redirect_stdout(output):
            cap.run("core:test", "source:test", pairs)
        self.assertNotIn("private-fixture", output.getvalue())
        return [json.loads(line) for line in output.getvalue().splitlines()]

    def test_fresh_pairs_and_scoped_cleanup(self):
        events = self.run_mock(5)
        self.assertEqual([row["event"] for row in events],
                         ["environment"] + ["case", "case", "comparison"] * 5 + ["complete"])
        nets = [a for a in self.commands if a[:2] == ("network", "create")]
        self.assertEqual(len({a[-1] for a in nets}), 10)
        self.assertTrue(all("--internal" in a for a in nets))
        creates = [a for a in self.commands if a[0] == "create"]
        self.assertEqual(len(creates), 20)
        for args in creates:
            self.assertEqual("--no-healthcheck" in args, "core:test" in args)
            self.assertIn("--pull=never", args)
            self.assertNotIn("--privileged", args)
            self.assertNotIn("-p", args)
        removals = [a for a in self.commands if "rm" in a]
        self.assertEqual(len(removals), 30)
        self.assertTrue(all(a[-1] == "owned" for a in removals))

    def test_failure_still_cleans_every_resource(self):
        for stage in ("alive", "ready", "read", "proof", "memory", "cleanup container"):
            with self.subTest(stage=stage):
                self.commands.clear()
                self.failure = stage
                with self.assertRaises(cap.Failure):
                    self.run_mock()
                self.assertIn(("volume", "rm", "owned"), self.commands)
                self.assertIn(("network", "rm", "owned"), self.commands)

    def test_missing_source_and_incomplete_pair(self):
        for problem in ("late", "dead", "malformed", "duplicate"):
            with self.subTest(problem=problem):
                def faulty(stage, *args, problem=problem, **kwargs):
                    if stage == "ready" and problem == "late":
                        return ""
                    if stage == "alive" and problem == "dead":
                        return "true\nfalse"
                    result = self.fake(stage, *args, **kwargs)
                    if stage == "read" and "CAPACITY_CASE=outage" in args:
                        if problem == "malformed":
                            return "private-fixture"
                        if problem == "duplicate":
                            return '{"hold_ms":1,' + result[1:]
                    return result

                output = io.StringIO()
                with patch.object(cap, "docker", faulty), contextlib.redirect_stdout(output), \
                        patch.object(cap.time, "monotonic", side_effect=[0, 181, 400]), self.assertRaises(cap.Failure):
                    cap.run("core:test", "source:test", 1)
                self.assertNotIn("comparison", output.getvalue())
                self.assertNotIn("complete", output.getvalue())

    def test_reader_errors_only_expose_known_messages(self):
        def message(reason):
            stderr = f"private-fixture\n2026/01/01 00:00:00 [seeder] FAIL: {reason}\n"
            error = subprocess.CalledProcessError(1, "private-fixture", stderr=stderr)
            with patch.object(cap.subprocess, "run", side_effect=error), self.assertRaises(cap.Failure) as raised:
                cap.docker("read", "exec")
            return str(raised.exception)

        for reason in (
            "viewer A: read 1: wrong bytes", "viewer B: read 99: short read",
            "viewer C: read 100: read error", "viewer D: read 192: wrong bytes",
            "viewer D: source hold timeout", "viewer D: source resume timeout",
            "viewer D: unexpected resume before release", "viewer D: seek marker failed",
            "viewer D: unexpected source.resumed before seek", "release marker failed",
            "source hold check failed", "viewer A: insufficient reads during outage",
        ):
            with self.subTest(reason=reason):
                self.assertEqual(message(reason), "read " + reason)
        for unknown in (
            "viewer A: read 0: wrong bytes", "viewer A: read 193: wrong bytes",
            "viewer A: read 01: short read", "viewer Z: read 1: read error",
            "viewer D: unexpected private-fixture before seek",
            "viewer A: read 1: wrong bytes /private-fixture",
            "/private-fixture viewer D: source hold timeout", "unrecognized private-fixture",
        ):
            with self.subTest(unknown=unknown):
                self.assertEqual(message(unknown), "read exited 1")

    def test_cli_failure_is_bounded_and_redacted(self):
        for error in (subprocess.TimeoutExpired("private-fixture", 5),
                      subprocess.CalledProcessError(1, "private-fixture")):
            out = io.StringIO()
            with patch.object(cap.subprocess, "run", side_effect=error) as call, \
                    contextlib.redirect_stderr(out):
                self.assertNotEqual(cap.main(["core:test", "source:test", "--pairs", "1"]), 0)
                self.assertGreater(call.call_args.kwargs["timeout"], 0)
                self.assertIn("environment", out.getvalue())
                self.assertNotIn("private-fixture", out.getvalue())
