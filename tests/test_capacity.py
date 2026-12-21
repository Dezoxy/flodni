"""The opt-in capacity runner, with a scripted Docker CLI and synthetic samples."""

import contextlib
import io
import json
import subprocess
import tempfile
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


def mixed_sample(case):
    data = sample("baseline" if case == "mixed-baseline" else "outage")
    data.update(case=case, cold_ms=34, reopen_ms=0.25, scan_bytes=1 << 20)
    return data


def matrix_sample(count=4, rate=25, layout="shared"):
    row = sample()["viewers"][0]
    return {
        "case": "matrix", "mbps": rate, "layout": layout,
        "viewers": [dict(row, id=letter, bytes=96 * 131072) for letter in "ABCDEFGH"[:count]],
    }


def matrix_metrics():
    lines = [
        "flodni_readahead_cache_bytes 500", "flodni_fetch_dedup_total 13",
        'flodni_demand_fetch_attempts_total{attempt="initial"} 11',
        'flodni_demand_fetch_attempts_total{attempt="retry"} 2',
    ]
    for name, label, values in (
        ("readahead_evictions_total", "reason", ("idle", "ahead", "behind")),
        ("readahead_discarded_fills_total", "source", ("pump", "prefetch", "demand")),
        ("demand_fetches_in_flight", "kind", ("direct", "ahead", "subtitle")),
    ):
        lines.extend(f'flodni_{name}{{{label}="{v}"}} 1' for v in values)
    for resource in ("data_slot", "wake_lifecycle"):
        lines.append(f'flodni_engine_waiters{{resource="{resource}"}} 0')
        for result in ("acquired", "cancelled", "timeout"):
            labels = f'{{resource="{resource}",result="{result}"}}'
            lines.append(f"flodni_engine_waits_total{labels} 1")
            lines.append(f"flodni_engine_wait_seconds_total{labels} 2.5e-2")
    return "\n".join(lines)


class Results(unittest.TestCase):
    def test_mixed_requires_verified_start_scan_hold_and_recovery(self):
        for case in ("mixed-slow", "mixed-cut"):
            for change in (
                lambda r: r.pop("cold_ms"), lambda r: r.update(cold_ms=0),
                lambda r: r.update(reopen_ms=False), lambda r: r.update(reopen_ms=float("nan")),
                lambda r: r.update(scan_bytes=(1 << 20) - 1), lambda r: r.update(scan_bytes=1048576.0),
                lambda r: r.update(hold_ms=1999), lambda r: r.update(extra="private-fixture"),
                lambda r: r["viewers"][0].update(during_hold=1),
                lambda r: r["viewers"][1].update(seek_ms=1),
                lambda r: r["viewers"][1].update(stalls=193),
                lambda r: r["viewers"][2].update(secret="private-fixture"),
                lambda r: r["viewers"][3].update(bytes=192 * 131072 - 1),
                lambda r: r["viewers"][3].update(seek_ms=2000),
                lambda r: r["viewers"][3].update(during_hold=1),
            ):
                data = mixed_sample(case)
                change(data)
                with self.assertRaises(cap.Failure):
                    cap.validate(data, case)
            data = mixed_sample(case)
            data["hold_ms"] = 2000
            self.assertEqual(cap.validate(data, case), data)
        base = mixed_sample("mixed-baseline")
        self.assertEqual(cap.validate(base, "mixed-baseline"), base)

    def test_matrix_requires_exact_requested_workload(self):
        for change in (
            lambda r: r.update(mbps=True), lambda r: r.update(mbps=8),
            lambda r: r.update(layout="separate"), lambda r: r.update(case="outage"),
            lambda r: r["viewers"].pop(), lambda r: r["viewers"].reverse(),
            lambda r: r["viewers"][0].update(id="B"),
            lambda r: r.update(hold_ms=0),
            lambda r: r["viewers"][0].update(extra="private-fixture"),
            lambda r: r["viewers"][3].update(bytes=96 * 131072 - 1),
            lambda r: r["viewers"][0].update(during_hold=1),
            lambda r: r["viewers"][3].update(seek_ms=1),
            lambda r: r["viewers"][1].update(stalls=97),
            lambda r: r["viewers"][2].update(p95_ms=float("nan")),
        ):
            result = matrix_sample()
            change(result)
            with self.assertRaises(cap.Failure):
                cap.validate(result, "matrix", (4, 25, "shared"))

    def test_matrix_requires_fixed_aggregate_metrics(self):
        text = matrix_metrics()
        stats = cap.matrix_stats(text)
        self.assertEqual(stats["demand_initial"], 11)
        self.assertEqual(stats["demand_retries"], 2)
        self.assertEqual(stats["deduplicated_fetches"], 13)
        self.assertEqual(stats["data_slot_waits"], 3)
        self.assertAlmostEqual(stats["wake_lifecycle_wait_seconds"], 0.075)
        self.assertEqual(stats["discarded_fills"], 3)
        for bad in (text + "\n" + text, text.split("\n", 1)[1],
                    text.replace(" 11", " -1"), text.replace("2.5e-2", "NaN")):
            with self.assertRaises(cap.Failure):
                cap.matrix_stats(bad)

    def test_matrix_requires_source_activity_but_allows_prefetch(self):
        for before, after, duration in [(0, 0, 1), (12, 4, 1), (0, 1, 0)]:
            with self.assertRaises(cap.Failure):
                cap.source_rate(before, after, duration)
        self.assertEqual(cap.source_rate(12, 12, 1)["sampled_source_mbps"], 0)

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
        self.configs = []
        self.redials = {}
        self.mixed_case = None
        self.failure = None

    def fake(self, stage, *args, **kwargs):
        self.commands.append(args)
        if stage == self.failure:
            raise cap.Failure(stage)
        if stage == "environment":
            return "aarch64 6 6200000000"
        if stage == "config":
            config = json.loads(Path(args[1]).read_text())
            self.configs.append(config)
            self.assertTrue(config["pump_on_open"])
            self.assertFalse(config["warm_on_add"] or config["telemetry"])
            self.assertEqual(config["read_ahead_budget_mb"], 64)
        if stage == "alive":
            return "true\ntrue"
        if stage == "ready":
            return "ready"
        if stage == "source bytes":
            return next(self.samples)
        if stage == "read" and "CAPACITY_CASE=matrix" in args:
            env = dict(item.split("=", 1) for item in args if item.startswith("CAPACITY_"))
            return json.dumps(matrix_sample(int(env["CAPACITY_VIEWERS"]),
                                            int(env["CAPACITY_MBPS"]), env["CAPACITY_LAYOUT"]))
        if stage == "read":
            case = next(v for v in args if v.startswith("CAPACITY_CASE=")).split("=")[1]
            if case.startswith("mixed-"):
                self.mixed_case = case
                return json.dumps(mixed_sample(case))
            data = sample(case)
            data["viewers"][0]["secret"] = "private-fixture"
            return json.dumps(data)
        if stage == "memory":
            metrics = matrix_metrics()
            if self.mixed_case:
                self.assertIn("engine_peer_redials_total", args[-1])
                fallback = int(self.mixed_case == "mixed-cut" and self.configs[-1].get("redial_dropped_peer", False))
                value = self.redials.get(self.mixed_case, fallback)
                if value is not None:
                    metrics += f"\nflodni_engine_peer_redials_total {value}"
                self.mixed_case = None
            return metrics + "\nVmRSS: 1 kB\nVmHWM: 2 kB\n" + "\n".join(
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

    def matrix_run(self, *args, samples=None, expected=0):
        self.samples = iter(samples or ["10", "2000010"] * 105)
        output, errors = io.StringIO(), io.StringIO()
        with patch.object(cap, "docker", self.fake), patch.object(cap.time, "sleep") as pause, \
                patch.object(cap.time, "monotonic", side_effect=[0, 1, 3] * 105), \
                contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
            code = cap.main(["core:test", "source:test", "--matrix", *args])
        self.assertEqual(code, expected, errors.getvalue())
        self.assertNotIn("private-fixture", output.getvalue() + errors.getvalue())
        if not code:
            pause.assert_called_with(0.25)
        return [json.loads(line) for line in output.getvalue().splitlines()]

    def mixed_run(self, *args, expected=0, profile="mixed"):
        output, errors = io.StringIO(), io.StringIO()
        with patch.object(cap, "docker", self.fake), contextlib.redirect_stdout(output), \
                contextlib.redirect_stderr(errors):
            code = cap.main(["core:test", "source:test", "--" + profile, *args])
        self.assertEqual(code, expected, errors.getvalue())
        self.diagnostic = errors.getvalue()
        self.assertNotIn("private-fixture", output.getvalue() + errors.getvalue())
        return [json.loads(line) for line in output.getvalue().splitlines()]

    def test_mixed_uses_matching_baselines_and_fresh_stacks(self):
        events = self.mixed_run()
        self.assertEqual(events[0]["target_mbps"], 25)
        self.assertIs(events[0]["redial_dropped_peer"], True)
        self.assertTrue(all(event["profile"] == "mixed" for event in events))
        self.assertEqual(events[-1], {"event": "complete", "cases": 3, "repeats": 5, "profile": "mixed"})
        self.assertEqual([cfg["redial_dropped_peer"] for cfg in self.configs], [True] * 15)
        cases = ("mixed-baseline", "mixed-slow", "mixed-cut")
        rows = [e for e in events if e["event"] == "case"]
        self.assertEqual([(r["repeat"], r["case"]) for r in rows],
                         [(i, case) for i in range(1, 6) for case in cases])
        for row in rows:
            self.assertEqual(row["core"]["demand_retries"], 2)
            self.assertEqual(row["core"]["peer_redials"], int(row["case"] == "mixed-cut"))
            self.assertEqual(row["buffer_bytes"], 10)
            self.assertEqual(row["scan_bytes"], 1 << 20)
            self.assertEqual((row["cold_ms"], row["reopen_ms"]), (34, 0.25))
        comparisons = [e for e in events if e["event"] == "comparison"]
        self.assertEqual([(e["repeat"], e["case"]) for e in comparisons],
                         [(i, case) for i in range(1, 6) for case in cases[1:]])
        for comparison in comparisons:
            self.assertEqual([v["id"] for v in comparison["viewers"]], list("ABC"))
        nets = [a[-1] for a in self.commands if a[:2] == ("network", "create")]
        self.assertEqual(len(set(nets)), 15)
        envs = [v for a in self.commands for v in a if v.startswith("CAPACITY_CASE=")]
        self.assertEqual(envs, ["CAPACITY_CASE=" + c for c in cases for _ in range(2)] * 5)
        for marker in ("source.held", "source.resumed", "source.served"):
            self.assertEqual(sum(marker in a[-1] for a in self.commands), 15)

    def test_mixed_redial_setting_is_scoped_to_the_opt_in(self):
        self.mixed_run("--repeats", "1")
        diagnostic = self.mixed_run("--repeats", "1", profile="mixed-default")
        self.assertIs(diagnostic[0]["redial_dropped_peer"], False)
        self.assertTrue(all(event["profile"] == "mixed-default" for event in diagnostic))
        cases = [e for e in diagnostic if e["event"] == "case"]
        self.assertEqual([e["case"] for e in cases], list(cap.MIXED))
        self.assertEqual([e["core"]["peer_redials"] for e in cases], [0, 0, 0])
        self.assertEqual(diagnostic[-1]["event"], "complete")
        pair = self.run_mock()
        matrix = self.matrix_run("--case", "1-8-separate", "--repeats", "1")
        self.assertNotIn("redial_dropped_peer", cap.CONFIG)
        self.assertEqual(self.configs[:3], [dict(cap.CONFIG, redial_dropped_peer=True)] * 3)
        self.assertEqual(self.configs[3:], [cap.CONFIG] * 6)
        for event in pair + matrix:
            self.assertNotIn("profile", event)
            self.assertNotIn("redial_dropped_peer", event)
            self.assertNotIn("peer_redials", event.get("core", {}))

    def test_mixed_requires_redial_evidence_per_case(self):
        for profile in ("mixed", "mixed-default"):
            for case in cap.MIXED:
                for bad in (None, "-1", "1.5", "+1", "01", "private-fixture", "9223372036854775808",
                            "1\nflodni_engine_peer_redials_total 1", "1\nflodni_engine_peer_redials_total{} 1"):
                    with self.subTest(profile=profile, case=case, bad=bad):
                        self.redials = {case: bad}
                        events = self.mixed_run("--repeats", "1", profile=profile, expected=1)
                        self.assertIn(f"{profile} repeat 1 {case}", self.diagnostic)
                        self.assertIn("redial", self.diagnostic)
                        self.assertEqual([e["event"] for e in events],
                                         ["environment"] + ["case"] * cap.MIXED.index(case))

    def test_mixed_redial_evidence_cannot_cross_profiles_or_cases(self):
        self.redials = {"mixed-baseline": 2, "mixed-slow": 1, "mixed-cut": 0}
        events = self.mixed_run("--repeats", "1", expected=1)
        self.assertIn("mixed-cut missing peer redial", self.diagnostic)
        self.assertEqual([e["event"] for e in events], ["environment", "case", "case"])
        for case in cap.MIXED:
            self.redials = {case: 1}
            events = self.mixed_run("--repeats", "1", profile="mixed-default", expected=1)
            self.assertIn(f"mixed-default repeat 1 {case} unexpected peer redial", self.diagnostic)
            self.assertNotIn("complete", [e["event"] for e in events])
        for arg in ("--mixed", "--matrix", "--pairs"):
            with self.assertRaises(SystemExit):
                self.mixed_run(arg, *(["1"] if arg == "--pairs" else []), profile="mixed-default")

    def test_mixed_default_propagates_tail_failure(self):
        fake = self.fake

        def read_error(stage, *args, **kwargs):
            if stage == "read" and "CAPACITY_CASE=mixed-cut" in args:
                raise cap.Failure("read viewer D: read 49: read error")
            return fake(stage, *args, **kwargs)

        with patch.object(self, "fake", read_error):
            events = self.mixed_run("--repeats", "1", profile="mixed-default", expected=1)
        self.assertIn("mixed-default repeat 1 mixed-cut read viewer D: read 49: read error", self.diagnostic)
        self.assertEqual([e["event"] for e in events], ["environment", "case", "case"])
        self.assertEqual(self.commands.count(("network", "rm", "owned")), 3)

    def test_mixed_compares_only_complete_repeats(self):
        def read(_core, _source, case, *, redial):
            self.assertTrue(redial)
            baseline = next(values)
            if baseline is None:
                raise cap.Failure("served")
            row = mixed_sample(case)
            row["viewers"][0]["p95_ms"] = baseline
            return row

        values = iter([10, 11, 12, 4, 8, 12, 9, 10, None])
        with patch.object(cap, "run_case", side_effect=read):
            events = self.mixed_run(expected=1)
        self.assertEqual([(e["repeat"], e["viewers"][0]["p95_ratio"])
                          for e in events if e["event"] == "comparison"],
                         [(1, 1.1), (1, 1.2), (2, 2), (2, 3)])
        self.assertNotIn("complete", [e["event"] for e in events])

    def test_mixed_smoke_and_incomplete_evidence(self):
        flags = ["--repeats", "1"]
        self.assertEqual(self.mixed_run(*flags)[-1]["repeats"], 1)
        for stage in ("proof", "served", "memory", "cleanup container"):
            self.commands.clear()
            self.failure = stage
            events = self.mixed_run(*flags, expected=1)
            self.assertEqual([row["event"] for row in events], ["environment"])
            self.assertIn(("network", "rm", "owned"), self.commands)
        for args in (["--case", "all"], ["--pairs", "1"], ["--matrix"], ["--repeats", "2"]):
            with self.assertRaises(SystemExit):
                self.mixed_run(*args)

    def test_mixed_served_marker_requires_exact_evidence(self):
        self.mixed_run("--repeats", "1")
        proof = next(a[-1] for a in self.commands if "source.served" in a[-1])
        with tempfile.TemporaryDirectory() as work:
            for value in (None, "1", "0", "11", "1\n"):
                if value is not None:
                    (Path(work) / "source.served").write_text(value)
                check = "sleep() { :; }; " + proof.replace("/e2e/", "./")
                result = subprocess.run(["sh", "-ec", check], cwd=work, capture_output=True,
                                        timeout=2, check=False)
                self.assertEqual(result.returncode == 0, value == "1")

    def test_matrix_default_and_controls(self):
        events = self.matrix_run()
        self.assertEqual(events[0]["event"], "environment")
        self.assertEqual(events[-1]["event"], "complete")
        rows = events[1:-1]
        self.assertEqual(len(rows), 105)
        actual = {(r["viewer_count"], r["mbps"], r["layout"], r["repeat"]) for r in rows}
        self.assertEqual(actual, {
            (n, rate, layout, repeat) for n in (1, 2, 4, 8) for rate in (8, 25, 80)
            for layout in ("shared", "separate") if n > 1 or layout == "separate"
            for repeat in range(1, 6)
        })
        nets = [a[-1] for a in self.commands if a[:2] == ("network", "create")]
        self.assertEqual(len(set(nets)), 105)
        envs = [sorted(v for v in a if v.startswith("CAPACITY_")) for a in self.commands
                if "CAPACITY_CASE=matrix" in a]
        self.assertEqual(len(envs), 210)
        self.assertEqual(envs[::2], envs[1::2])
        self.assertFalse(any("source.held" in v for a in self.commands for v in a))

    def test_matrix_smoke_and_failure(self):
        flags = ["--case", "8-80-shared", "--repeats", "1"]
        env, row, end = self.matrix_run(*flags)
        self.assertEqual(end, {"event": "complete", "cases": 1, "repeats": 1})
        self.assertEqual([v["id"] for v in row["viewers"]], list("ABCDEFGH"))
        self.assertEqual(row["sampled_source_mbps"], 8)
        self.assertEqual(row["source_total_bytes"], 2000010)
        self.assertEqual(row["sampled_source_bytes"], 2000000)
        self.assertEqual(row["core"]["demand_retries"], 2)
        self.assertEqual(row["buffer_bytes"], 10)
        for bad in (["1", "0"], ["0", "0"], ["-1"], ["2.0"], ["private-fixture"]):
            self.commands.clear()
            self.assertEqual(self.matrix_run(*flags, samples=bad, expected=1), [env])
            self.assertIn(("network", "rm", "owned"), self.commands)
        for args in (["--case", "1-25-shared"], ["--pairs", "1"], ["--repeats", "0"]):
            with self.assertRaises(SystemExit):
                self.matrix_run(*args)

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

    def test_known_reader_errors_match_workload(self):
        for mode, reason, known in (
            ("matrix", "viewer H: read 96: wrong bytes", True),
            ("matrix", "viewer H: read 97: wrong bytes", False),
            ("matrix", "viewer Z: read 1: wrong bytes", False),
            ("baseline", "viewer H: read 1: wrong bytes", False),
            ("matrix", "insufficient matrix overlap", True),
            ("matrix", "insufficient matrix overlap /private-fixture", False),
            ("outage", "insufficient matrix overlap", False),
            ("mixed-baseline", "cold read: read 1: short read", True),
            ("mixed-slow", "reopen read: open failed", True),
            ("mixed-cut", "background scan: read 8: wrong bytes", True),
            ("mixed-cut", "viewer D: receipt marker failed", True),
            ("mixed-cut", "viewer D: source hold check failed", True),
            ("mixed-cut", "background scan outside viewer window", True),
            ("mixed-cut", "background scan: read 9: wrong bytes", False),
            ("mixed-cut", "cold read: read 2: wrong bytes", False),
            ("mixed-slow", "background scan: open failed private-fixture", False),
            ("outage", "background scan outside viewer window", False),
        ):
            error = subprocess.CalledProcessError(1, "private-fixture", stderr=f"FAIL: {reason}")
            with patch.object(cap.subprocess, "run", side_effect=error), self.assertRaises(cap.Failure) as raised:
                cap.docker("read", "exec", "-e", "CAPACITY_CASE=" + mode)
            self.assertEqual(str(raised.exception), "read " + reason if known else "read exited 1")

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
