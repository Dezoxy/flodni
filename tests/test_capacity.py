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
    names = "ABCDEFGH"[:count] if count <= 8 else [f"V{i+1:02d}" for i in range(count)]
    return {
        "case": "matrix", "mbps": rate, "layout": layout,
        "viewers": [dict(row, id=letter, bytes=96 * 131072) for letter in names],
    }


def shared_sample(phase):
    data = matrix_sample(2, 25, "shared")
    scan = phase == "scan"
    data["shared"] = {
        "phase": phase, "opens": 4 if scan else 0, "known": 36, "empty": 6,
        "regions": {
            "A": {"samples": 20, "known": 12 if scan else 16, "empty": 3 if scan else 0},
            "B": {"samples": 20, "known": 16 if scan else 18, "empty": 0 if scan else 6},
            "scanner": {"samples": 8 if scan else 0, "known": 8 if scan else 0, "empty": 3 if scan else 0},
            "other": {"samples": 0 if scan else 8, "known": 0 if scan else 2, "empty": 0},
        },
    }
    if scan:
        data["scan_bytes"] = 16 << 20
    for row, seek in zip(data["viewers"], (160, 48)):
        row.update(bytes=24 << 20, mbps=24, seek_ms=30, stalls=int(scan))
        row["shared"] = {
            "seek_mib": seek, "post_seek_overlap": 140, "during_scan": 8 if scan else 0,
            "observed_seconds": 8.388608, "longest_ms": 600 if scan else 200,
            "slow_reads": 3, "deadline_misses": 5,
        }
    return data


def poll_sample():
    return {"pairs": 2, "open_sessions": 4, "gap_ms": 2000, "min_reads": 2,
            "dashboard_bytes": 116, "prometheus_bytes": 46}


def matrix_metrics(*, idle=False):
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
        count = 0 if idle and name == "demand_fetches_in_flight" else 1
        lines.extend(f'flodni_{name}{{{label}="{v}"}} {count}' for v in values)
    for resource in ("data_slot", "wake_lifecycle"):
        lines.append(f'flodni_engine_waiters{{resource="{resource}"}} 0')
        for result in ("acquired", "cancelled", "timeout"):
            labels = f'{{resource="{resource}",result="{result}"}}'
            lines.append(f"flodni_engine_waits_total{labels} 1")
            lines.append(f"flodni_engine_wait_seconds_total{labels} 2.5e-2")
    return "\n".join(lines)


class Results(unittest.TestCase):
    def test_shared_seek_coverage(self):
        for phase in ("baseline", "scan"):
            result = cap.validate(shared_sample(phase), "matrix", cap.MATRIX["2-25-shared"], shared=phase)
            a, b = result["viewers"]
            self.assertEqual(a["shared"]["seek_empty_fraction"], 0 if phase == "baseline" else 0.25)
            self.assertEqual(b["shared"]["seek_empty_fraction"], 1 / 3 if phase == "baseline" else 0)
        data = shared_sample("baseline")
        regions = data["shared"]["regions"]
        regions["scanner"], regions["other"] = regions["other"], regions["scanner"]
        with self.assertRaises(cap.Failure):
            cap.validate(data, "matrix", cap.MATRIX["2-25-shared"], shared="baseline")

    def test_shared_seek_rejects_bad_evidence(self):
        for change in (
            lambda d: d.pop("shared"), lambda d: d.update(scan_bytes=0),
            lambda d: d["shared"].update(phase="baseline"), lambda d: d["shared"].update(opens=3),
            lambda d: d["shared"].update(empty=4), lambda d: d["shared"].update(known=0, empty=0),
            lambda d: d["shared"].update(private="synthetic"),
            lambda d: d["shared"].pop("regions"),
            lambda d: d["shared"]["regions"].pop("scanner"),
            lambda d: d["shared"]["regions"].update(extra={}),
            lambda d: d["shared"]["regions"]["other"].update(samples=1),
            lambda d: d["shared"]["regions"]["other"].update(known=False),
            lambda d: d["shared"]["regions"]["other"].update(empty=-1),
            lambda d: d["shared"]["regions"]["A"].update(samples=11),
            lambda d: d["shared"]["regions"]["A"].update(known=21),
            lambda d: d["shared"]["regions"]["A"].update(empty=13),
            lambda d: d["shared"]["regions"]["A"].update(extra="private"),
            lambda d: d["shared"].update(known=35),
            lambda d: d["viewers"][1].update(bytes=12 << 20), lambda d: d["viewers"][1].update(seek_ms=0),
            lambda d: d["viewers"][0]["shared"].update(seek_mib=48),
            lambda d: d["viewers"][0]["shared"].update(post_seek_overlap=1),
            lambda d: d["viewers"][1]["shared"].update(during_scan=1),
            lambda d: d["viewers"][1]["shared"].update(during_scan=141),
            lambda d: d["viewers"][1]["shared"].update(longest_ms=499),
            lambda d: d["viewers"][1]["shared"].update(slow_reads=0),
            lambda d: d["viewers"][1]["shared"].update(deadline_misses=True),
            lambda d: d["viewers"][1]["shared"].update(observed_seconds=float("nan")),
            lambda d: d["viewers"][1]["shared"].update(observed_seconds=3),
            lambda d: d["viewers"][1]["shared"].update(extra="synthetic"),
        ):
            data = shared_sample("scan")
            change(data)
            with self.assertRaises(cap.Failure):
                cap.validate(data, "matrix", cap.MATRIX["2-25-shared"], shared="scan")
        for workload in (cap.MATRIX["2-25-separate"], cap.MATRIX["4-25-shared"]):
            with self.assertRaises(cap.Failure):
                cap.validate(shared_sample("scan"), "matrix", workload, shared="scan")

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

    def test_poll_requires_exact_workload_and_bounded_aggregate_evidence(self):
        workload = (4, 25, "separate")
        data = matrix_sample(*workload)
        with self.assertRaises(cap.Failure):
            cap.validate(data, "matrix", workload, poll=True)
        for proof in (poll_sample(), dict(poll_sample(), gap_ms=2000.5, min_reads=94,
                                          dashboard_bytes=524288, prometheus_bytes=4194304)):
            data["poll"] = proof
            self.assertEqual(cap.validate(data, "matrix", workload, poll=True)["poll"], proof)
        with self.assertRaises(cap.Failure):
            cap.validate(data, "matrix", workload)
        with self.assertRaises(cap.Failure):
            cap.validate(dict(matrix_sample(), poll=proof), "matrix", (4, 25, "shared"), poll=True)
        for field, invalid in (
            ("pairs", (1, 3, 2.0)), ("open_sessions", (3, 5, 4.0)),
            ("gap_ms", (1999.9, "2000", float("inf"), float("nan"))),
            ("min_reads", (1, 95, 2.0)), ("dashboard_bytes", (False, 1, 115, 524289)),
            ("prometheus_bytes", (True, 1, 45, 4194305)), ("extra", ("private-fixture",)),
        ):
            for value in invalid:
                with self.subTest(field=field, value=value), self.assertRaises(cap.Failure):
                    data["poll"] = {**poll_sample(), field: value}
                    cap.validate(data, "matrix", workload, poll=True)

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
        self.read_error = None
        self.poll = poll_sample()
        self.p95 = None
        self.oom_flags = {}
        self.exited = False
        self.cg_change = None
        self.failure = None

    def fake(self, stage, *args, **kwargs):
        self.commands.append(args)
        if stage == self.failure:
            raise cap.Failure(stage)
        if stage == "environment":
            return "aarch64 6 6200000000"
        if stage in ("core create", "source create"):
            return ("a" if stage == "core create" else "b") * 64
        if stage == "OOM check":
            self.assertEqual(args[:-1], ("container", "inspect", "--format", "{{.State.OOMKilled}}"))
            self.assertIn(args[-1], ("a" * 64, "b" * 64))
            answer = self.oom_flags.get(args[-1][0], "false")
            if answer is None:
                raise cap.Failure("inspect failed")
            return answer
        if stage == "config":
            config = json.loads(Path(args[1]).read_text())
            self.configs.append(config)
            self.assertTrue(config["pump_on_open"])
            self.assertFalse(config["warm_on_add"] or config["telemetry"])
            self.assertEqual(config["read_ahead_budget_mb"], 64)
        if stage == "alive":
            return "false\ntrue" if self.exited else "true\ntrue"
        if stage == "ready":
            return "ready"
        if stage == "source bytes":
            return next(self.samples)
        if stage == "read" and self.read_error:
            self.exited = self.failure == "exit after read"
            reason, self.read_error = self.read_error, None
            raise cap.Failure(reason)
        if stage == "read" and "CAPACITY_CASE=matrix" in args:
            env = dict(item.split("=", 1) for item in args if item.startswith("CAPACITY_"))
            data = matrix_sample(int(env["CAPACITY_VIEWERS"]), int(env["CAPACITY_MBPS"]), env["CAPACITY_LAYOUT"])
            if "CAPACITY_SHARED_SEEK" in env:
                data = shared_sample(env["CAPACITY_SHARED_SEEK"])
            if self.p95 is not None:
                data["viewers"][-1]["p95_ms"] = next(self.p95)
            if env.get("CAPACITY_POLL") == "1":
                data["poll"] = self.poll
            return json.dumps(data)
        if stage == "read":
            case = next(v for v in args if v.startswith("CAPACITY_CASE=")).split("=")[1]
            if case.startswith("mixed-"):
                self.mixed_case = case
                return json.dumps(mixed_sample(case))
            data = sample(case)
            data["viewers"][0]["secret"] = "private-fixture"
            return json.dumps(data)
        if stage in ("core cgroup", "source cgroup"):
            limit = (3 if stage == "core cgroup" else 2) << 30
            answer = f"current 100\nlimit {limit}\noom 0\noom_kill 0\npeak 120\nswap 10"
            if self.cg_change and self.cg_change[0] == stage:
                answer = answer.replace(*self.cg_change[1:])
            return answer
        if stage == "memory":
            metrics = matrix_metrics(idle=kwargs.get("idle", False))
            if args and "read_stalls_total" in args[-1]:
                metrics += "".join(
                    f'\nflodni_read_stalls_total{{confirmed="{confirmed}",cause="{cause}",origin="pump_behind",role="{role}"}} 1'
                    for confirmed in ("true", "false") for cause in ("seek", "playback")
                    for role in ("primary", "second")
                )
            if self.mixed_case:
                self.assertIn("engine_peer_redials_total", args[-1])
                fallback = int(self.mixed_case == "mixed-cut" and self.configs[-1].get("redial_dropped_peer", False))
                value = self.redials.get(self.mixed_case, fallback)
                if value is not None:
                    metrics += f"\nflodni_engine_peer_redials_total {value}"
                self.mixed_case = None
            retained = {"piece_complete", "piece_partial", "piece_free", "readahead", "readahead_pool"}
            return metrics + "\nVmRSS: 1 kB\nVmHWM: 2 kB\n" + "\n".join(
                f'flodni_cache_buffer_bytes{{holder="{h}"}} {int(h in retained or not kwargs.get("idle"))}'
                for h in cap.HOLDERS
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

    def matrix_run(self, *args, samples=None, expected=0, mode="--matrix"):
        self.samples = iter(samples or ["10", "2000010"] * 105)
        output, errors = io.StringIO(), io.StringIO()
        with patch.object(cap, "docker", self.fake), patch.object(cap.time, "sleep") as pause, \
                patch.object(cap.time, "monotonic", side_effect=[0, 1, 3] * 105), \
                contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
            code = cap.main(["core:test", "source:test", mode, *args])
        self.assertEqual(code, expected, errors.getvalue())
        self.assertNotIn("private-fixture", output.getvalue() + errors.getvalue())
        self.diagnostic = errors.getvalue()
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

    def test_shared_seek_uses_fresh_stacks_and_matching_viewers(self):
        with patch.object(cap, "local_image_ids", return_value=["core:test", "source:test"]):
            events = self.matrix_run(mode="--shared-seek")
        self.assertEqual(events[-1], {"event": "complete", "profile": "shared-seek", "cases": 2, "repeats": 5})
        cases = [e for e in events if e["event"] == "case"]
        self.assertEqual([e["shared"]["phase"] for e in cases],
                         ["baseline", "scan", "scan", "baseline"] * 2 + ["baseline", "scan"])
        for event in cases:
            self.assertEqual(event["layout"], "shared")
            self.assertEqual(event["viewer_count"], 2)
            self.assertEqual(event["shared"]["empty"], 6)
            self.assertEqual(event["core"]["pump_behind_stalls"], 8)
        comparisons = [e for e in events if e["event"] == "comparison"]
        self.assertEqual(len(comparisons), 5)
        for comparison in comparisons:
            self.assertEqual([v["id"] for v in comparison["viewers"]], ["A", "B"])
            for row in comparison["viewers"]:
                self.assertAlmostEqual(row["stalls_per_observed_hour_delta"], 3600 / 8.388608)
                self.assertEqual(row["longest_ms_delta"], 400)
                self.assertAlmostEqual(row["seek_empty_fraction_delta"], 0.25 if row["id"] == "A" else -1 / 3)
        nets = [a[-1] for a in self.commands if a[:2] == ("network", "create")]
        self.assertEqual(len(set(nets)), 10)
        self.assertEqual(self.commands.count(("network", "rm", "owned")), 10)
        for args in self.commands:
            if any(arg.startswith("CAPACITY_SHARED_SEEK=") for arg in args):
                self.assertIn("capacity-read", args)
                self.assertIn("CAPACITY_LAYOUT=shared", args)

    def test_shared_seek_errors_are_scoped_and_redacted(self):
        for reason, known in (
            ("shared coverage unavailable", True), ("insufficient shared progress", True),
            ("no complete poll during shared scan", True), ("no complete poll during shared scan file", False),
            ("shared polls outside viewer window", True), ("shared polls outside viewer window file", False),
            ("viewer B: read 192: wrong bytes", True), ("viewer B: read 193: wrong bytes", False),
            ("shared scan: read 32: short read", True), ("shared scan: read 33: short read", False),
            ("shared session unavailable private-fixture", False),
        ):
            error = subprocess.CalledProcessError(1, "private-fixture", stderr=f"FAIL: {reason}")
            for flags in ([], ["-e", "CAPACITY_SHARED_SEEK=scan"]):
                with patch.object(cap.subprocess, "run", side_effect=error), self.assertRaises(cap.Failure) as raised:
                    cap.docker("read", "exec", "-e", "CAPACITY_CASE=matrix", *flags)
                self.assertEqual(str(raised.exception), "read " + reason if known and flags else "read exited 1")

    def test_shared_seek_fails_closed_before_comparison(self):
        fake = self.fake

        def bad_scan(stage, *args, **kwargs):
            if stage == "read" and "CAPACITY_SHARED_SEEK=scan" in args:
                data = shared_sample("scan")
                data["shared"]["regions"]["B"]["known"] = 0
                data["shared"]["known"] -= 16
                return json.dumps(data)
            return fake(stage, *args, **kwargs)

        with patch.object(self, "fake", bad_scan), patch.object(cap, "local_image_ids", return_value=["core:test", "source:test"]):
            events = self.matrix_run("--repeats", "1", mode="--shared-seek", expected=1)
        self.assertEqual([e["event"] for e in events], ["environment", "case"])
        self.assertIn("shared-seek repeat 1 scan", self.diagnostic)
        self.assertEqual(self.commands.count(("network", "rm", "owned")), 2)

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

    def soak_run(self, mode="smoke", *, expected=0, mutate=None, delay=0, suspend=0):
        self.samples = iter(["1234"] * 400)  # Warm cycles need no new payload.
        output, errors = io.StringIO(), io.StringIO()
        elapsed = wall = reads = 0

        def sleep(seconds):
            nonlocal elapsed, wall
            if seconds == 130:
                seconds += delay
                wall += suspend
            elapsed += seconds
            wall += seconds

        def fake(stage, *args, **kwargs):
            nonlocal reads
            if stage == "read":
                reads += 1
                sleep(4)
            if stage == "services":
                answer = "\n".join(c * 64 + " true 2026-01-01T00:00:00Z 0 false" for c in "ab")
            elif stage in ("idle", "source memory"):
                gib = 3 if stage == "idle" else 2
                answer = f"current 100\nlimit {gib << 30}\noom 0\noom_kill 0"
                if stage == "idle":
                    answer += ("\nstart_ticks 123\nreaders 0\nflodni_sessions_open 0\n"
                               "flodni_playing_pumps 0\ngo_memstats_heap_inuse_bytes 2048\n"
                               f"go_goroutines {100 + reads}\nprocess_open_fds 80\n")
                    answer += self.fake("memory", idle=True)
            else:
                answer = self.fake(stage, *args, **kwargs)
            return mutate(stage, answer) if mutate and reads else answer

        with patch.object(cap, "docker", fake), patch.object(cap.time, "sleep", sleep), \
                patch.object(cap.time, "monotonic", lambda: elapsed), patch.object(cap.time, "time", lambda: wall), \
                contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
            code = cap.main(["core:test", "source:test", "--soak", mode])
        self.assertEqual(code, expected, errors.getvalue())
        self.assertNotIn("a" * 64, output.getvalue() + errors.getvalue())
        lines = [json.loads(line) for line in output.getvalue().splitlines()]
        self.assertEqual(lines[-1]["event"] == "complete", expected == 0)
        return lines

    def test_soak_smoke_reuses_services_and_waits_for_each_idle_sample(self):
        env, first, last, end = self.soak_run()
        self.assertEqual(env["profile"], "soak-smoke")
        self.assertEqual([first["cycle"], last["cycle"], end["cycles"]], [1, 2, 2])
        self.assertEqual(last["idle_change"]["goroutines"], 1)
        self.assertEqual(last["idle"]["buffer_bytes"], 5)
        self.assertEqual(last["idle"]["piece_free_bytes"], 1)
        self.assertEqual(last["idle"]["source_oom_kill"], 0)
        self.assertEqual(last["idle"]["source_memory_bytes"], 100)
        self.assertEqual(last["idle"]["heap_inuse_bytes"], 2048)
        self.assertEqual(last["sampled_source_bytes"], 0)
        self.assertGreaterEqual(last["timestamp"] - first["timestamp"], 130)
        self.assertEqual(len(self.configs), 1)
        self.assertEqual(sum("--log-driver=none" in cmd for cmd in self.commands), 2)
        self.assertEqual(sum("CAPACITY_SOAK=1" in cmd for cmd in self.commands), 1)
        for cmd in (c for c in self.commands if "CAPACITY_CASE=matrix" in c):
            self.assertIn("CAPACITY_VIEWERS=4", cmd)
            self.assertIn("CAPACITY_LAYOUT=separate", cmd)
            self.assertIn("CAPACITY_MBPS=25", cmd)
            self.assertEqual("CAPACITY_SOAK=1" in cmd, cmd[0] == "create")

    def test_soak_six_hours_requires_repeated_batches(self):
        lines = self.soak_run("6h")
        self.assertEqual(lines[-1]["profile"], "soak-6h")
        self.assertEqual(lines[-1]["cycles"], 161)
        self.assertGreaterEqual(lines[-1]["elapsed_seconds"], 6 * 3600)
        self.assertLess(lines[-2]["elapsed_seconds"] - 134.25, 6 * 3600)
        for args in ({"delay": 60}, {"delay": -1}, {"suspend": 1000}):
            self.soak_run("6h", expected=1, **args)

    def test_soak_fails_closed_on_missing_evidence_restart_or_unsettled_work(self):
        for target, old, new in (
            ("services", "true", "false"), ("services", "2026", "2027"),
            ("services", "0 false", "1 false"), ("idle", "ticks 123", "ticks 124"),
            ("idle", "readers 0", "readers 1"), ("idle", "sessions_open 0", "sessions_open 1"),
            ("idle", "playing_pumps 0", "playing_pumps 1"),
            ("idle", 'kind="ahead"} 0', 'kind="ahead"} 1'),
            ("idle", 'resource="data_slot"} 0', 'resource="data_slot"} 1'),
            ("idle", "process_open_fds 80", ""), ("idle", "oom 0", "oom 1"),
            ("source memory", "oom_kill 0", ""), ("source memory", "oom_kill 0", "oom_kill 1"),
            ("source memory", "current 100", "current 100\ncurrent 200"),
            ("source memory", "limit 2147483648", "limit max"),
        ):
            with self.subTest(field=old, replacement=new):
                def replace(stage, s, target=target, old=old, new=new):
                    return s.replace(old, new) if stage == target else s

                self.soak_run(expected=1, mutate=replace)

    def test_soak_rejects_each_active_loan_while_allowing_retained_buffers(self):
        for holder in ("demand", "pump", "prefetch", "readahead_copy", "warmup_write"):
            with self.subTest(holder=holder):
                def outstanding(stage, text, holder=holder):
                    key = f'flodni_cache_buffer_bytes{{holder="{holder}"}} '
                    return text.replace(key + "0", key + "1") if stage == "idle" else text

                self.soak_run(expected=1, mutate=outstanding)

    @unittest.skipUnless(hasattr(cap.signal, "SIGHUP"), "no SIGHUP")
    def test_soak_handles_hangup_then_restores_previous_handler(self):
        with patch.object(cap.signal, "signal") as install:
            self.soak_run()
            self.assertEqual(install.call_args_list[0].args, (cap.signal.SIGHUP, cap.signal.default_int_handler))
            install.assert_called_with(cap.signal.SIGHUP, install.return_value)

    def test_soak_interruption_and_cleanup_failure_prevent_completion(self):
        def interrupt(stage, answer):
            if stage == "idle":
                raise KeyboardInterrupt
            return answer

        self.soak_run(expected=1, mutate=interrupt)
        for kind in ("container", "volume", "network"):
            self.assertTrue(any(c[:2] == (kind, "rm") for c in self.commands))
        self.failure = "cleanup volume"
        self.soak_run(expected=1)

    def test_overload_is_explicit_and_runs_the_requested_profiles(self):
        events = self.matrix_run(mode="--overload")
        self.assertEqual(len(events), 62)
        self.assertEqual(events[0]["profile"], "overload")
        self.assertFalse(any("--log-driver=none" in cmd for cmd in self.commands))
        self.assertEqual(events[-1], {"event": "complete", "profile": "overload", "cases": 12, "repeats": 5})
        self.assertEqual({(e["viewer_count"], e["mbps"], e["layout"], e["repeat"])
                          for e in events[1:-1]}, {
            (n, rate, layout, repeat) for n in (16, 32) for rate in (8, 25, 80)
            for layout in ("shared", "separate") for repeat in range(1, 6)
        })
        _, row, _ = self.matrix_run("--case", "32-80-shared", "--repeats", "1", mode="--overload")
        self.assertEqual([r["id"] for r in row["viewers"]], [f"V{i:02d}" for i in range(1, 33)])
        self.assertEqual(row["sampled_source_mbps"], 8)
        self.assertEqual(row["cgroups"]["core"]["peak_bytes"], 120)
        self.assertEqual(row["cgroups"]["source"]["swap_bytes"], 10)
        for mode, name in (("--matrix", "16-25-separate"), ("--overload", "8-25-shared")):
            with self.assertRaises(SystemExit):
                self.matrix_run("--case", name, mode=mode)
        for bad in ("A", "V17", "V00", "V1", "V02"):
            data = matrix_sample(16)
            data["viewers"][0]["id"] = bad
            with self.assertRaises(cap.Failure):
                cap.validate(data, "matrix", (16, 25, "shared"))

    def test_overload_continues_after_read_error_but_cannot_complete(self):
        self.read_error = "read viewer V03: read 84: read error"
        lines = self.matrix_run("--repeats", "1", mode="--overload", expected=1, samples=["10"] * 24)
        self.assertEqual(len(lines), 13)
        self.assertEqual([row["event"] for row in lines], ["environment", "failed"] + ["case"] * 11)
        failed = lines[1]
        self.assertEqual(failed["error"], "read viewer V03: read 84: read error")
        self.assertEqual(failed["layout"], "separate")
        self.assertEqual(failed["core"]["demand_retries"], 2)
        self.assertEqual(failed["cgroups"]["core"]["swap_bytes"], 10)
        self.assertEqual(failed["cgroups"]["source"]["oom_kill"], 0)
        self.assertIn("1 failed", self.diagnostic)
        self.assertEqual(sum(cmd[:2] == ("network", "rm") for cmd in self.commands), 12)

    def test_overload_stops_on_bad_bytes_infrastructure_or_memory_pressure_failure(self):
        for reason in ("read viewer V03: read 84: wrong bytes", "read timed out", "read exited 1",
                       "read viewer V03: close failed",
                       "read viewer V03: read 84: short read", "read viewer V03: read 84: unexpected read status"):
            self.read_error = reason
            lines = self.matrix_run("--repeats", "1", mode="--overload", expected=1)
            self.assertEqual([row["event"] for row in lines], ["environment", "failed"])
            self.assertEqual(lines[-1]["error"], reason)
        for service in ("core cgroup", "source cgroup"):
            for old, new in (("oom 0", "oom 1"), ("oom_kill 0", "oom_kill 1")):
                for reason in (None, "read viewer V03: read 84: read error"):
                    self.read_error = reason
                    self.cg_change = (service, old, new)
                    lines = self.matrix_run("--repeats", "1", mode="--overload", expected=1)
                    self.assertEqual([row["event"] for row in lines], ["environment", "failed"])
                    self.assertEqual(lines[-1]["cgroups"][service.split()[0]][old.split()[0]], 1)
            for missing in ("current 100", "peak 120", "swap 10", "oom_kill 0"):
                self.cg_change = (service, missing, "")
                lines = self.matrix_run("--repeats", "1", mode="--overload", expected=1)
                self.assertEqual(len(self.configs), sum(c[:2] == ("network", "rm") for c in self.commands))
                self.assertNotEqual(lines[-1]["event"], "complete")

    def test_overload_confirms_oom_before_cleanup_on_startup_or_sampling_failure(self):
        for stage, flags, role in (
            ("exit after read", {"a": "true"}, "core"),
            ("ready", {"b": "true"}, "source"),
            ("memory", {"a": "true"}, "core"),
            ("source cgroup", {"a": None, "b": "true"}, "source"),
            ("core cgroup", {"a": "true", "b": "true"}, "core and source"),
        ):
            with self.subTest(stage=stage):
                self.commands.clear()
                self.failure, self.oom_flags, self.exited = stage, flags, False
                self.read_error = "read viewer V06: read 75: read error" if stage == "exit after read" else None
                lines = self.matrix_run("--repeats", "1", mode="--overload", expected=1)
                self.assertEqual([row["event"] for row in lines], ["environment"])
                self.assertIn(f"OOM killed {role}", self.diagnostic)
                if stage == "exit after read":
                    self.assertIn("read viewer V06: read 75: read error, container exited", self.diagnostic)
                checks = [i for i, cmd in enumerate(self.commands) if cmd[:2] == ("container", "inspect")]
                self.assertEqual(len(checks), 2)
                self.assertLess(checks[-1], next(i for i, cmd in enumerate(self.commands) if "rm" in cmd))

    def test_overload_inconclusive_inspect_preserves_failure_and_cleanup_is_mandatory(self):
        for flag in ("false", None, "true\nprivate-fixture"):
            self.oom_flags = {"a": flag}
            self.failure = "memory"
            self.read_error = "read viewer V06: read 75: short read"
            self.matrix_run("--repeats", "1", mode="--overload", expected=1)
            self.assertTrue(self.diagnostic.endswith("read viewer V06: read 75: short read, memory\n"))
        self.failure = "cleanup container"
        self.read_error = "read viewer V06: read 75: read error"
        lines = self.matrix_run("--repeats", "1", mode="--overload", expected=1)
        self.assertIn("cleanup failed for container", self.diagnostic)
        self.assertEqual([row["event"] for row in lines], ["environment"])

    def test_close_failure_is_scoped_to_overload_viewers(self):
        for viewer, known in (("V16", True), ("V17", False), ("A", False)):
            reason = f"viewer {viewer}: close failed"
            error = subprocess.CalledProcessError(1, "private-fixture", stderr=f"FAIL: {reason}")
            with patch.object(cap.subprocess, "run", side_effect=error), self.assertRaises(cap.Failure) as raised:
                cap.docker("read", "exec", "-e", "CAPACITY_CASE=matrix", "-e", "CAPACITY_VIEWERS=16")
            self.assertEqual(str(raised.exception), "read " + reason if known else "read exited 1")

    def test_overload_error_ids_are_bounded(self):
        for count, name, known in ((32, "V32", True), (16, "V16", True), (16, "V17", False),
                                   (32, "V33", False), (8, "V01", False), (16, "A", False)):
            reason = f"viewer {name}: read 96: wrong bytes"
            error = subprocess.CalledProcessError(1, "private-fixture", stderr=f"FAIL: {reason}")
            with patch.object(cap.subprocess, "run", side_effect=error), self.assertRaises(cap.Failure) as raised:
                cap.docker("read", "exec", "-e", "CAPACITY_CASE=matrix", "-e", f"CAPACITY_VIEWERS={count}")
            self.assertEqual(str(raised.exception), "read " + reason if known else "read exited 1")

    def test_poll_pairs_fresh_four_viewer_stacks_and_only_flags_the_reader(self):
        self.p95 = iter(range(10))
        events = self.matrix_run(mode="--poll")
        self.assertEqual(events[-1], {"event": "complete", "profile": "poll", "cases": 2, "repeats": 5})
        self.assertTrue(all(e["profile"] == "poll" for e in events))
        self.assertEqual(len(events), 17)
        for repeat in range(1, 6):
            baseline, polling, comparison = events[3 * repeat - 2:3 * repeat + 1]
            self.assertEqual([r["repeat"] for r in (baseline, polling, comparison)], [repeat] * 3)
            self.assertEqual([baseline["phase"], polling["phase"]], ["baseline", "polling"])
            self.assertNotIn("poll", baseline)
            self.assertEqual(polling["poll"], poll_sample())
            self.assertEqual(comparison["event"], "comparison")
            self.assertEqual([row["id"] for row in comparison["viewers"]], list("ABCD"))
            d = comparison["viewers"][-1]
            base = 2 * (repeat - 1)
            self.assertEqual(d, {"id": "D", "baseline_ms": base, "poll_ms": base + 1,
                                 "p95_ratio": (base + 1) / base if base else None})
        nets = [a[-1] for a in self.commands if a[:2] == ("network", "create")]
        self.assertEqual(len(set(nets)), 10)
        workloads = [cmd for cmd in self.commands if "CAPACITY_CASE=matrix" in cmd]
        self.assertEqual(["CAPACITY_POLL=1" in cmd for cmd in workloads], [False, False, False, True] * 5)
        for cmd in workloads:
            for field in ("CAPACITY_VIEWERS=4", "CAPACITY_LAYOUT=separate", "CAPACITY_MBPS=25"):
                self.assertIn(field, cmd)
            if "CAPACITY_POLL=1" in cmd:
                self.assertEqual(cmd[0], "exec")
        self.assertEqual(self.configs, [cap.CONFIG] * 10)

    def test_poll_smoke_and_incomplete_pair(self):
        self.assertEqual(len(self.matrix_run("--repeats", "1", mode="--poll")), 5)
        for proof in (None, {}, dict(poll_sample(), extra="private-fixture")):
            self.poll = proof
            lines = self.matrix_run("--repeats", "1", mode="--poll", expected=1)
            self.assertEqual([row["event"] for row in lines], ["environment", "case"])
            self.assertIn("poll repeat 1 polling", self.diagnostic)
        self.assertEqual(sum(cmd[:2] == ("network", "rm") for cmd in self.commands), 8)
        with self.assertRaises(SystemExit):
            self.matrix_run("--case", "4-25-separate", mode="--poll")

    def test_poll_errors_are_fixed_and_scoped(self):
        for reason in ("invalid CAPACITY_POLL", "dashboard poll failed", "prometheus poll failed",
                       "insufficient poll overlap", "dashboard poll failed private-fixture"):
            for flag in ("CAPACITY_POLL=1", "CAPACITY_POLL=0"):
                error = subprocess.CalledProcessError(1, "private-fixture", stderr=f"FAIL: {reason}")
                with patch.object(cap.subprocess, "run", side_effect=error), self.assertRaises(cap.Failure) as raised:
                    cap.docker("read", "exec", "-e", "CAPACITY_CASE=matrix", "-e", flag)
                known = flag == "CAPACITY_POLL=1" and "private-fixture" not in reason
                self.assertEqual(str(raised.exception), "read " + reason if known else "read exited 1")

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
            ("matrix", "viewer A: read 3: unexpected read status", True),
            ("mixed-baseline", "cold read: read 1: unexpected read status", True),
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
