"""Synthetic Docker and observer tests for the pressure matrix."""

import contextlib
import io
import json
import threading
import unittest
from pathlib import Path
from unittest.mock import patch

import test_capacity as fixture
from e2e import capacity as cap
from e2e import pressure

CLI = ["private-core", "private-source"]
IMAGES = {ref: "sha256:" + letter * 64 for ref, letter in zip(CLI, "ab")}


class Pressure(unittest.TestCase):
    def setUp(self):
        self.runner = fixture.Runner()
        self.runner.setUp()
        self.runner.samples = iter(["10", "2000010"] * 15)
        self.requests = []
        self.profiles = []
        self.reading = threading.Event()
        self.observed = threading.Event()
        self.change = None
        self.reader = None
        self.piece_budget = False

    def snapshot(self, stage):
        active = stage == "pressure active"
        cpu = {"pressure before": 100, "pressure active": 160, "pressure after": 300}[stage]
        text = self.runner.fake("memory") + "\n" + self.runner.fake("core cgroup")
        text += f"""
go_memory_limit_bytes {self.limit << 20}
go_memory_used_bytes 1024
go_memstats_heap_inuse_bytes 800
start_ticks 987654321
readers {int(active)}
before_pid {43210 if active else 0}
before_ticks {55667788 if active else 0}
before_fds {16 if active else 0}
after_pid {43210 if active else 0}
after_ticks {55667788 if active else 0}
after_fds {16 if active else 0}
flodni_sessions_open {int(active)}
flodni_playing_pumps 0
anon 70
file 20
usage_usec {cpu}
"""
        if self.piece_budget:
            text += f"""flodni_piece_cache_budget_bytes {128 << 20}
flodni_piece_cache_pressure {int(active and self.layout == "separate")}
flodni_piece_cache_trimmed_bytes_total 0
"""
        if self.change and self.change[0] == stage:
            text = text.replace(*self.change[1:])
        return text

    def docker(self, stage, *args, **kwargs):
        self.requests.append((stage, args))
        if stage == "image":
            return IMAGES[args[-1]] + " linux arm64"
        if stage == "core create":
            self.reading.clear()
            self.observed.clear()
            self.limit = 1500 if "GOMEMLIMIT=1500MiB" in args else 0
        if stage == "source create":
            layout = next(s.split("=")[1] for s in args if s.startswith("CAPACITY_LAYOUT="))
            self.layout = layout
        if stage == "config":
            config = json.loads(Path(args[1]).read_text())
            self.profiles.append((self.layout, config["pump_on_open"], self.limit))
            expected = dict(cap.CONFIG, pump_on_open=config["pump_on_open"])
            if self.piece_budget:
                expected["piece_cache_budget_mib"] = 128
            self.assertEqual(config, expected)
            return ""
        if stage.startswith("pressure "):
            if stage == "pressure active":
                self.reading.wait(2)
                self.observed.set()
            if self.runner.failure == stage:
                raise cap.Failure("/private-fixture")
            return self.snapshot(stage)
        if stage == "read":
            self.reading.set()
            self.assertTrue(self.observed.wait(2))
            if self.reader:
                return json.dumps(self.reader)
        return self.runner.fake(stage, *args, **kwargs)

    def invoke(self, args=CLI, status=1):
        self.piece_budget = "--piece-budget" in args
        output = io.StringIO()
        with (
            patch.object(cap, "docker", self.docker),
            patch.object(cap.time, "sleep"),
            contextlib.redirect_stdout(output),
            contextlib.redirect_stderr(output),
        ):
            result = pressure.main(args)
        text = output.getvalue()
        self.assertEqual(result, status, text[:400])
        for private in (
            "private-",
            *IMAGES.values(),
            "flodni-capacity-",
            "/e2e",
            "987654321",
            ": 43210",
            ": 55667788",
        ):
            self.assertNotIn(private, text)
        events = [json.loads(line) for line in text.splitlines()]
        self.assertEqual(events[-1]["event"], "failed" if status else "summary")
        if status:
            self.assertFalse(any(e["event"] == "summary" for e in events))
        if self.profiles:
            for role in ("container", "network", "volume"):
                self.assertIn("cleanup " + role, [stage for stage, _ in self.requests])
        return events

    def test_isolated_profiles_and_simultaneous_measurements(self):
        original = cap.CONFIG.copy()
        # A newer Core can expose disabled metrics even without the flag.
        self.change = (
            "pressure active",
            "flodni_playing_pumps 0",
            (
                "flodni_playing_pumps 0\nflodni_piece_cache_budget_bytes 0\n"
                "flodni_piece_cache_pressure 0\nflodni_piece_cache_trimmed_bytes_total 0"
            ),
        )
        events = self.invoke(status=0)
        self.assertEqual(cap.CONFIG, original)
        self.assertNotIn("piece_cache_", json.dumps(events))
        self.assertEqual(
            self.profiles,
            [
                ("shared", False, 0),
                ("separate", False, 0),
                ("separate", True, 0),
                ("separate", False, 1500),
                ("separate", True, 1500),
            ],
        )
        self.assertEqual(events[-1]["cases"], 5)
        rows = [r for r in events if r["event"] == "case"]
        self.assertEqual(len(rows), 5)
        for row in rows:
            self.assertGreaterEqual(row["samples"], 1)
            self.assertEqual(row["cpu_usage_usec"], 200)
            self.assertEqual(row["rss_bytes"], 1024)
            self.assertEqual(row["peak_rss_bytes"], 2048)
            self.assertEqual(row["cpu_window"], "core_cgroup_around_read_batch")
            self.assertEqual(row["verified_bytes"], 16 * 96 * 131072)
            self.assertEqual(row["stalls"], 0)
            self.assertEqual(row["viewers"][-1]["id"], "V16")
            self.assertEqual(row["viewers"][0]["max_gap_ms"], 60)
            self.assertEqual(row["viewers"][0]["first_ms"], 20)
            sample = row["peak_buffer_sample"]
            self.assertEqual(sample["go_memory_limit_bytes"], row["gomemlimit_mib"] << 20)
            self.assertEqual(sample["buffer_bytes"], 10)
            self.assertEqual(sample["piece_bytes"], 3)
            self.assertEqual(sample["loan_bytes"], 5)
            self.assertEqual(sample["readahead_bytes"], 1)
            self.assertEqual(sample["readahead_payload_bytes"], 500)
            self.assertEqual(sample["demand_in_flight"], 3)
            self.assertEqual(sample["demand_retries"], 2)
            self.assertEqual(row["active_max"]["go_memory_used_bytes"], 1024)
            self.assertEqual(row["cgroups"]["source"]["peak_bytes"], 120)
        creates = [args for stage, args in self.requests if stage == "core create"]
        self.assertEqual(len({args[args.index("--label") + 1] for args in creates}), 5)
        for args, (_, _, limit) in zip(creates, self.profiles):
            self.assertIn(IMAGES[CLI[0]], args)
            self.assertIn("--pull=never", args)
            self.assertIn("GOMEMLIMIT=1500MiB" if limit else "GOMEMLIMIT=off", args)
        for stage, args in self.requests:
            if stage == "source create":
                self.assertIn(IMAGES[CLI[1]], args)
                self.assertFalse(any(s.startswith("GOMEMLIMIT=") for s in args))
            if stage == "read":
                self.assertIn("GOMEMLIMIT=off", args)
                self.assertIn("CAPACITY_VIEWERS=16", args)
                self.assertIn("CAPACITY_MBPS=25", args)
            if stage == "pressure active":
                self.assertIn("go_memory_limit_bytes", args[-1])
                self.assertIn("go_memory_used_bytes", args[-1])
                self.assertIn("cpu.stat", args[-1])

    def test_piece_budget_evidence_per_profile_and_repeat(self):
        original = cap.CONFIG.copy()
        events = self.invoke(CLI + ["--piece-budget", "--repeats", "3"], status=0)
        self.assertEqual(cap.CONFIG, original)
        self.assertNotIn("piece_cache_budget_mib", original)
        self.assertEqual(events[-1]["cases"], 15)
        for event in events:
            self.assertEqual(event["piece_cache_budget_mib"], 128)
            if event["event"] == "summary":
                continue
            data = event.get("active_max", event)
            self.assertEqual(data["flodni_piece_cache_budget_bytes"], 128 << 20)
            self.assertEqual(data["flodni_piece_cache_pressure"], int(event["layout"] == "separate"))
            self.assertEqual(data["flodni_piece_cache_trimmed_bytes_total"], 0)

    def test_piece_budget_allows_increasing_trimmed_bytes(self):
        self.change = (
            "pressure after",
            "flodni_piece_cache_trimmed_bytes_total 0",
            "flodni_piece_cache_trimmed_bytes_total 5",
        )
        self.invoke(CLI + ["--piece-budget"], status=0)
        for stage, args in self.requests:
            if stage.startswith("pressure "):
                for name in ("budget_bytes", "pressure", "trimmed_bytes_total"):
                    self.assertIn("piece_cache_" + name, args[-1])

    def test_piece_budget_requires_complete_and_consistent_measurements(self):
        for stage, old, new in (
            ("before", f"flodni_piece_cache_budget_bytes {128 << 20}", "flodni_piece_cache_budget_bytes 0"),
            ("active", "flodni_piece_cache_pressure 0", ""),
            (
                "active",
                "flodni_piece_cache_pressure 0",
                'flodni_piece_cache_pressure 0\nflodni_piece_cache_pressure{label="private-fixture"} 1',
            ),
            ("active", "flodni_piece_cache_pressure 0", "flodni_piece_cache_pressure 1"),
            ("active", "flodni_piece_cache_pressure 1", "flodni_piece_cache_pressure 0"),
            ("active", "flodni_piece_cache_pressure 1", "flodni_piece_cache_pressure 2"),
            (
                "active",
                "flodni_piece_cache_trimmed_bytes_total 0",
                "flodni_piece_cache_trimmed_bytes_total 8",
            ),
            ("after", "flodni_piece_cache_trimmed_bytes_total 0", ""),
        ):
            with self.subTest(stage=stage, old=old, new=new):
                self.setUp()
                self.change = ("pressure " + stage, old, new)
                row = self.invoke(CLI + ["--repeats", "1", "--piece-budget"])[-1]
                self.assertEqual(row["layout"], "separate" if old.endswith(" 1") else "shared")

    def test_piece_budget_only_accepts_a_flag(self):
        for args in (["--piece-budget", "128"], ["--piece-budget"] * 2, ["--repeats", "--piece-budget", "1"]):
            self.invoke(CLI + args, status=2)
            self.assertFalse(self.requests)

    def test_repeat_order_and_arguments(self):
        rows = self.invoke(CLI + ["--repeats", "3"], status=0)
        self.assertEqual(rows[-1]["cases"], 15)
        self.assertEqual(self.profiles[5:10], self.profiles[:5][::-1])
        for args in ([], CLI + ["--repeats", "2"], CLI + ["--other"], ["--private-core", "x"]):
            self.setUp()
            self.invoke(args, status=2)
            self.assertFalse(self.requests)

    def test_incomplete_or_inconsistent_evidence(self):
        for stage, old, new in (
            ("before", "go_memory_limit_bytes 0", "go_memory_limit_bytes 1"),
            ("active", "go_memory_used_bytes 1024", ""),
            ("active", "go_memory_limit_bytes 0", "go_memory_limit_bytes 0\ngo_memory_limit_bytes 0"),
            ("active", "go_memory_used_bytes 1024", "go_memory_used_bytes NaN"),
            ("active", "readers 1", "readers 0"),
            ("active", "VmHWM: 2 kB", "VmHWM: 0 kB"),
            ("active", "flodni_sessions_open 1", "flodni_sessions_open 0"),
            ("active", 'holder="pump"', 'holder="private-holder"'),
            ("active", 'attempt="retry"', 'attempt="other"'),
            ("active", "peak 120", "peak 90"),
            ("active", "oom_kill 0", "oom_kill 1"),
            ("active", "start_ticks 987654321", "start_ticks 42"),
            ("after", "usage_usec 300", "usage_usec 90"),
            ("after", "go_memory_limit_bytes 0", "go_memory_limit_bytes 1"),
            ("after", "swap 10", "swap -1"),
        ):
            with self.subTest(stage=stage, old=old):
                self.setUp()
                self.change = ("pressure " + stage, old, new)
                self.invoke()

    def test_failures_are_sanitized_and_cleanup_runs(self):
        for stage in ("pressure active", "pressure after", "cleanup volume"):
            with self.subTest(stage=stage):
                self.setUp()
                self.runner.failure = stage
                self.invoke()
        self.setUp()
        self.runner.read_error = "read viewer V03: read 84: wrong bytes"
        failure = self.invoke()[-1]
        self.assertEqual(failure["stage"], "read")
        self.assertEqual(failure["reason"], "wrong_bytes")
        self.assertEqual(failure["peak_buffer_sample"]["buffer_bytes"], 10)
        self.setUp()
        self.reader = fixture.matrix_sample(16)
        self.reader["viewers"][0]["bytes"] -= 1
        self.invoke()
        self.setUp()
        self.runner.cg_change = ("source cgroup", "oom 0", "oom 2")
        self.assertEqual(self.invoke()[-1]["stage"], "oom")

    def test_peak_between_samples_is_visible(self):
        self.change = ("pressure after", "VmHWM: 2 kB", "VmHWM: 3 kB")
        cases = [e for e in self.invoke(status=0) if e["event"] == "case"]
        self.assertEqual(cases[-1]["peak_rss_bytes"], 3072)
        self.assertEqual(cases[-1]["active_max"]["peak_rss_bytes"], 2048)

    def test_limit_mismatch_after_successes_suppresses_summary(self):
        target = 1500 << 20
        self.change = ("pressure before", f"go_memory_limit_bytes {target}", "go_memory_limit_bytes 0")
        events = self.invoke()
        self.assertEqual(len([e for e in events if e["event"] == "case"]), 3)
        self.assertEqual(events[-1]["reason"], "effective_limit")

    def test_interrupt_and_ambiguous_evidence_fail_closed(self):
        original = self.docker

        def interrupt(stage, *args, **kwargs):
            if stage == "read":
                self.reading.set()
                raise KeyboardInterrupt
            return original(stage, *args, **kwargs)

        self.docker = interrupt
        self.assertEqual(self.invoke()[-1]["stage"], "read")
        self.setUp()
        self.docker = original
        self.change = ("pressure active", "readers 1", "readers 2")
        self.invoke()

    def test_oom_after_container_exit(self):
        self.runner.read_error = "private-error"
        self.runner.failure = "exit after read"
        self.runner.oom_flags = {"a": "true"}
        self.assertEqual(self.invoke()[-1]["stage"], "oom")

    def test_only_same_reader_with_all_files_bracketing_scrape_counts(self):
        for old, new in (
            ("before_fds 16", "before_fds 15"),
            ("after_fds 16", "after_fds 15"),
            ("after_pid 43210", "after_pid 0"),
            ("after_pid 43210", "after_pid 43211"),
            ("after_ticks 55667788", "after_ticks 55667789"),
            ("before_fds 16", ""),
        ):
            with self.subTest(old=old, new=new):
                self.setUp()
                self.change = ("pressure active", old, new)
                row = self.invoke()[-1]
                self.assertEqual(row["stage"], "observer")
                self.assertEqual(row["samples"], 0)

    def test_transitions_are_ignored_around_proven_samples(self):
        self.limit = 0
        data = self.snapshot("pressure active")
        with patch.object(
            cap,
            "docker",
            side_effect=[
                data.replace("before_fds 16", "before_fds 12"),
                data,
                data.replace("after_fds 16", "after_fds 0"),
            ],
        ):
            flags = [pressure.snapshot("core", "active", 0)[1] for _ in range(3)]
        self.assertEqual(flags, [False, True, False])
        script = pressure.SNAPSHOT
        self.assertLess(script.index("reader_fds before"), script.index("/metrics/prometheus"))
        self.assertGreater(script.index("reader_fds after"), script.index("cpu.stat"))
        self.assertIn('readlink -z "$proc"/fd/', script)
