"""Simulate the mixed-day qualification with scripted reads and clocks."""

import contextlib
import io
import json
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, call, patch

from e2e import mixed_day as day


class ReaderTests(unittest.TestCase):
    def setUp(self):
        self.payload = "1.0 1.1\n2.0 2.2\n3.0 3.3\n" + "a" * 64 + "  -\n"

    def report(self, payload, start=1.5, end=2.5):
        return day.read_report(payload, 12, 4, "a" * 64, (start, end), (1.5, 2.5))

    def test_digest_and_reads_before_during_and_after_imports(self):
        result = self.report(self.payload)
        self.assertEqual(result["bytes"], 12)
        self.assertAlmostEqual(result["first_ms"], 100)
        self.assertAlmostEqual(result["p95_ms"], 300)
        self.assertAlmostEqual(result["mbps"], 96 / 2.3 / 1e6)
        self.assertNotIn("aaaa", str(result))
        for bad in (
            self.payload.replace("a", "b"),
            self.payload.replace("2.0 2.2\n", ""),
            self.payload.replace("2.2", "1.9"),
            self.payload.replace("2.2", "nan"),
            self.payload.replace("2.2", "inf"),
            self.payload.replace("1.1", "2.1"),
        ):
            with self.assertRaises((ValueError, RuntimeError)):
                self.report(bad)
        for start, end in ((1.1, 2.5), (1.5, 3.0), (1.5, 2.1)):
            with self.assertRaises(RuntimeError):
                self.report(self.payload, start, end)


class ProfileTests(unittest.TestCase):
    def exercise(self, profile, *, idle=130, active=50, drift=0, restart=False, reset=False):
        now = 0
        stack = Mock()

        def sample():
            n = stack.idle.call_count - 1
            return (
                ["id", n if restart == "container" else "bridge", "id", "id",
                 n if restart == "process" else 0, 10, 10, 10],
                {"rss_bytes": 100 + n, "fds": 2},
                {"confirmed_seconds": 10 * n, "confirmed_stalls": n,
                 "failed_starts": 0, "served": n, "starts": n,
                 "data_slot_waits": 10 - n if reset else n},
            )

        def workload(cycle):
            nonlocal now
            self.assertEqual(stack.workload.call_count, cycle)
            now += active
            return {"viewers": {}, "imports": 2}

        def sleep(seconds):
            nonlocal now
            self.assertEqual(seconds, 130)
            now += idle

        stack.idle.side_effect = sample
        stack.workload.side_effect = workload
        with (
            patch.object(day.time, "monotonic", side_effect=lambda: now),
            patch.object(day.time, "time", side_effect=lambda: now + (drift if now else 0)),
            patch.object(day.time, "sleep", side_effect=sleep),
            patch.object(day.cap, "emit") as emit,
        ):
            summary = day.run_cycles(stack, profile)
        self.assertEqual(emit.call_count, stack.workload.call_count)
        self.assertEqual(emit.call_args.kwargs["profile"], "mixed-day-" + profile)
        self.assertEqual(emit.call_args.kwargs["idle_change"]["rss_bytes"], summary["cycles"] - 1)
        return summary

    def test_profile_durations_are_distinct(self):
        for profile, cycles in (("smoke", 2), ("1h", 20), ("6h", 120), ("12h", 240), ("24h", 480)):
            with self.subTest(profile=profile):
                row = self.exercise(profile)
                self.assertEqual(row["cycles"], cycles)
                self.assertEqual(row["elapsed_seconds"], cycles * 180)
                self.assertEqual(row["totals"]["stalls_per_confirmed_hour"], 360)
                self.assertEqual(row["totals"]["failed_starts"], 0)

    def test_boundaries_and_last_whole_cycle(self):
        self.assertEqual(self.exercise("1h", active=51)["elapsed_seconds"], 3620)
        for profile, cycles in (("1h", 20), ("6h", 120), ("12h", 240), ("24h", 480)):
            self.assertEqual(self.exercise(profile, drift=-4)["cycles"], cycles + 1)
            self.assertEqual(self.exercise(profile, drift=4)["cycles"], cycles)
        self.exercise("smoke", idle=145, drift=10)
        for change in (
            {"idle": 129}, {"idle": 146}, {"active": 171},
            {"drift": -11}, {"drift": 11}, {"restart": "process"}, {"reset": True},
        ):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                self.exercise("smoke", **change)

    def test_clock_restart_and_reset_reasons(self):
        for change, reason, observed in (
            ({"idle": 146}, "idle_interval", 146), ({"active": 171}, "cycle_interval", 301),
            ({"drift": -11}, "clock_divergence", -11), ({"restart": "process"}, "process_identity", None),
            ({"restart": "container"}, "container_identity", None),
            ({"reset": True}, "counter_reset", None),
        ):
            with self.subTest(change=change), self.assertRaises(RuntimeError) as raised:
                self.exercise("smoke", **change)
            self.assertEqual(raised.exception.reason, reason)
            self.assertEqual(raised.exception.observed, observed)

    def test_failure_fields_reject_untrusted_labels_and_values(self):
        for exc in (RuntimeError("PRIVATE"), day.CheckFailure("PRIVATE", 3, "flodni")):
            self.assertEqual(day.failure_fields(exc, "PRIVATE", "PRIVATE"),
                             {"stage": "unknown", "reason": "operation_failed"})
        for value in (float("nan"), float("inf"), True, -2**53, "PRIVATE"):
            exc = day.CheckFailure("idle_interval", value, "PRIVATE")
            self.assertEqual(day.failure_fields(exc, "idle", 2),
                             {"stage": "idle", "reason": "idle_interval", "cycle": 2})
        self.assertEqual(day.failure_fields(KeyboardInterrupt(), "setup", 0),
                         {"stage": "setup", "reason": "interrupted"})

    def test_missing_confirmation_does_not_make_zero_rate(self):
        with self.assertRaises(RuntimeError):
            day.delta({"confirmed_seconds": 0}, {"confirmed_seconds": 0})

    def test_cleanup_precedes_complete_and_exceptions_are_redacted(self):
        for fail in ("setup", "workload", "cleanup", ""):
            with (
                self.subTest(fail=fail), patch.object(day.cap, "local_image_ids", return_value=["a", "b", "c"]),
                patch.object(day, "MixedStack", autospec=True) as stack, patch.object(day, "run_cycles", return_value={}) as run,
                patch.object(day.cap, "cleanup") as cleanup, contextlib.redirect_stdout(io.StringIO()) as out,
            ):
                stack.return_value.label = "fixture"
                if fail:
                    {"setup": stack.return_value.setup, "workload": run, "cleanup": cleanup}[fail].side_effect = RuntimeError("PRIVATE")
                result = day.main(["--profile", "smoke"])
                cleanup.assert_called_once()
                self.assertEqual(result, int(bool(fail)))
                self.assertNotIn("PRIVATE", out.getvalue())
                event = json.loads(out.getvalue().splitlines()[-1])
                self.assertEqual(event["event"], "failure" if fail else "complete")
                self.assertEqual(event["profile"], "mixed-day-smoke")
                if fail:
                    self.assertEqual(event["reason"], "operation_failed")
                    self.assertEqual(event.get("cleanup_failed", False), fail == "cleanup")


def metrics():
    from test_capacity import matrix_metrics

    lines = [
        matrix_metrics(idle=True),
        "go_memstats_heap_inuse_bytes 6851", "go_goroutines 36",
        "flodni_sessions_open 0", "flodni_playing_pumps 0",
        "flodni_fuse_oldest_in_flight_read_seconds 0", "flodni_playback_starts_total 7",
        "flodni_confirmed_playback_seconds_total 12.5",
        "flodni_piece_cache_pressure 1", f"flodni_piece_cache_budget_bytes {day.BUDGET_MIB << 20}",
    ]
    lines.extend(f'flodni_cache_buffer_bytes{{holder="{name}"}} 0' for name in day.cap.HOLDERS)
    lines.extend(
        f'flodni_play_outcomes_total{{outcome="{name}"}} {value}'
        for name, value in (("served", 6), ("failed_start", 1), ("interrupted", 0), ("short", 0))
    )
    for name in ("wake_refused", "unconfirmed_read_refused_reads", "cache_volume_refusals",
                 "usenet_window_cache_refusals", "play_failed_reads", "fuse_read_timeouts"):
        lines.append(f"flodni_{name}_total 0")
    for cause in ("seek", "other"):
        lines.append(f'flodni_usenet_fuse_read_stalls_total{{cause="{cause}"}} 5')
    for reason in ("eio", "timeout"):
        lines.append(f'flodni_usenet_fuse_read_failures_total{{reason="{reason}"}} 0')
    for cause in ("seek", "playback"):
        for origin in ("evicted", "pump_behind", "no_pump", "swarm"):
            for role in ("primary", "second"):
                for confirmed in ("true", "false"):
                    lines.append(
                        f'flodni_read_stalls_total{{confirmed="{confirmed}",cause="{cause}",'
                        f'origin="{origin}",role="{role}"}} 1'
                    )
    return "\n".join(lines)


class EvidenceTests(unittest.TestCase):
    def setUp(self):
        self.stack = day.MixedStack(None, None)
        self.stack.execute = Mock(side_effect=self.proc)
        self.stack.control = Mock(return_value=metrics())
        self.services = "\n".join(
            c * 64 + " true 2026-03-01T04:05:06Z 0 false" for c in "abcd"
        )
        self.change = None

    def proc(self, role, *args):
        data = (
            f"current 1024\nlimit {day.LIMITS_MIB[role] << 20}\noom 0\noom_kill 0\n"
            "media_fds 0\nticks 5000\nVmRSS: 100 kB\nVmHWM: 201 kB\nrss_kib 100\nfds 55"
        )
        if self.change:
            data = data.replace(*self.change)
        return data.encode()

    def idle(self):
        with patch.object(day.run, "docker", return_value=self.services.encode()):
            return self.stack.idle()

    def test_idle_process_and_metric_evidence(self):
        identity, sample, measured = self.idle()
        self.assertEqual(len(identity), 8)
        self.assertEqual(sample["rss_bytes"], 102400)
        self.assertEqual(sample["bridge_fds"], 55)
        self.assertEqual(measured["confirmed_seconds"], 12.5)
        self.assertEqual(measured["confirmed_stalls"], 16)
        self.assertEqual(measured["failed_starts"], 1)
        totals = day.delta(dict.fromkeys(measured, 0), measured)
        self.assertEqual(totals["failed_starts_per_confirmed_hour"], 288)
        self.assertEqual(measured["usenet_stalls"], 10)
        self.assertEqual(measured["data_slot_waits"], 3)
        self.assertEqual(measured["data_slot_timeout"], 1)
        self.assertAlmostEqual(measured["wake_lifecycle_wait_seconds"], 0.075)

    def test_idle_rejects_leaks_oom_restart_missing_or_invalid_evidence(self):
        for old, new in (
            ("sessions_open 0", "sessions_open 1"), ("playing_pumps 0", "playing_pumps 1"),
            ('holder="pump"} 0', 'holder="pump"} 1024'),
            ('kind="direct"} 0', 'kind="direct"} 1'),
            ('resource="data_slot"} 0', 'resource="data_slot"} 1'),
            ("seconds_total 12.5", "seconds_total NaN"),
            ("seconds_total 12.5", "seconds_total inf"),
            ('outcome="failed_start"', 'outcome="unknown"'),
            ('origin="evicted"', 'origin="other"'),
            ("wake_refused_total 0", "wake_refused_total -1"),
        ):
            with self.subTest(old=old), self.assertRaises((day.cap.Failure, RuntimeError)):
                self.stack.control.return_value = metrics().replace(old, new)
                self.idle()
        self.stack.control.return_value = metrics()
        for change in (
            ("oom 0", "oom 1"), ("oom_kill 0", "oom_kill 1"), ("limit ", "absent "),
            ("ticks 5000", "ticks 0"), ("fds 55", "fds 0"), ("rss_kib 100", "rss_kib 0"),
        ):
            with self.subTest(change=change), self.assertRaises((day.cap.Failure, RuntimeError)):
                self.change = change
                self.idle()
        self.change = None
        original = self.services
        for change in (("true", "false"), (" 0 false", " 1 false"), (" 0 false", " 0 true")):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                self.services = original.replace(*change)
                self.idle()

    def test_idle_failure_reports_attempted_cycle_after_seventeen_successes(self):
        stack = self.stack
        stack.setup = Mock()
        stack.workload = Mock(return_value={})
        snapshot = metrics()

        def counters(_):
            n = stack.cycle
            text = snapshot.replace("starts_total 7", f"starts_total {7 + n}")
            text = text.replace('outcome="served"} 6', 'outcome="served"} ' + str(6 + n))
            text = text.replace("seconds_total 12.5", f"seconds_total {12.5 + n}")
            return text.replace("sessions_open 0", "sessions_open 1") if n == 18 else text

        def clock():
            return sleep.call_count * 130

        stack.control.side_effect = counters
        with (
            patch.object(day.cap, "local_image_ids", return_value=["a", "b", "c"]),
            patch.object(day, "MixedStack", return_value=stack),
            patch.object(day.run, "docker", return_value=self.services.encode()),
            patch.object(day.time, "sleep") as sleep,
            patch.object(day.time, "monotonic", side_effect=clock),
            patch.object(day.time, "time", side_effect=clock),
            patch.object(day.cap, "cleanup") as cleanup,
            contextlib.redirect_stdout(io.StringIO()) as out,
        ):
            self.assertEqual(day.main(["--profile", "1h"]), 1)
        cleanup.assert_called_once_with(stack.label)
        events = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual([e["event"] for e in events], ["environment"] + ["cycle"] * 17 + ["failure"])
        self.assertEqual(events[-1], {
            "event": "failure", "profile": "mixed-day-1h", "stage": "idle", "cycle": 18,
            "reason": "sessions_open", "role": "flodni", "observed": 1,
        })

    def failure(self, *, cleanup_error=False, cycle=18):
        stack = self.stack
        stack.setup = Mock()

        def run(stack, profile):
            stack.stage_name = "idle"
            stack.cycle = cycle
            self.idle()

        with (
            patch.object(day.cap, "local_image_ids", return_value=["a", "b", "c"]),
            patch.object(day, "MixedStack", return_value=stack),
            patch.object(day, "run_cycles", side_effect=run),
            patch.object(day.cap, "cleanup", side_effect=RuntimeError("PRIVATE") if cleanup_error else None) as cleanup,
            contextlib.redirect_stdout(io.StringIO()) as out,
        ):
            self.assertEqual(day.main(["--profile", "6h"]), 1)
        cleanup.assert_called_once_with(stack.label)
        self.assertNotIn("PRIVATE", out.getvalue())
        self.assertNotIn("a" * 64, out.getvalue())
        events = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual([e["event"] for e in events], ["environment", "failure"])
        return events[-1]

    def test_idle_failure_reports_only_fixed_evidence_and_survives_cleanup_error(self):
        for old, new, reason, value in (
            ("sessions_open 0", "sessions_open 2", "sessions_open", 2),
            ("playing_pumps 0", "playing_pumps 1", "playing_pumps", 1),
            ("read_seconds 0", "read_seconds 0.125", "read_in_flight", 0.125),
            ('holder="pump"} 0', 'holder="pump"} 1024', "borrowed_pump_bytes", 1024),
            ('kind="direct"} 0', 'kind="direct"} 2', "demand_in_flight", 2),
            ('resource="data_slot"} 0', 'resource="data_slot"} 3', "data_slot_waiters", 3),
            ('resource="wake_lifecycle"} 0', 'resource="wake_lifecycle"} 1', "wake_lifecycle_waiters", 1),
        ):
            with self.subTest(reason=reason):
                self.stack.control.return_value = metrics().replace(old, new)
                self.assertEqual(self.failure(cleanup_error=True), {
                    "event": "failure", "profile": "mixed-day-6h", "stage": "idle", "cycle": 18,
                    "reason": reason, "role": "flodni", "observed": value, "cleanup_failed": True,
                })

    def test_read_age_requires_one_complete_unlabelled_sample(self):
        name = "flodni_fuse_oldest_in_flight_read_seconds"
        for extra in ("", " 0", " 0 extra", "\t1", '{role="PRIVATE"} 1', "  0"):
            for duplicate in (True, False):
                if not duplicate and extra == " 0":
                    continue
                with self.subTest(extra=extra, duplicate=duplicate):
                    sample = name + extra
                    if duplicate:
                        sample += "\n" + name + " 0"
                    self.stack.control.return_value = metrics().replace(name + " 0", sample)
                    with self.assertRaises(day.CheckFailure) as raised:
                        self.idle()
                    self.assertEqual(raised.exception.reason, "core_sample_unavailable")
        self.stack.control.return_value = metrics() + f"\n# HELP {name} age\n{name}_other 1\n{name}:sum 1"
        self.idle()

    def test_unavailable_samples_never_report_restart_or_leak(self):
        for old, new in (("read_seconds 0", "read_seconds NaN"), ("read_seconds 0", "read_seconds 1e-9999"),
                         ("sessions_open 0", "sessions_open PRIVATE"), ("go_goroutines", "PRIVATE")):
            with self.subTest(new=new):
                self.stack.control.return_value = metrics().replace(old, new)
                self.assertEqual(self.failure()["reason"], "core_sample_unavailable")
        self.stack.control.side_effect = RuntimeError("PRIVATE")
        self.assertEqual(self.failure()["reason"], "core_sample_unavailable")
        self.stack.execute.side_effect = RuntimeError("PRIVATE")
        self.assertEqual(self.failure()["reason"], "process_sample_unavailable")
        self.services = "PRIVATE"
        self.assertEqual(self.failure()["reason"], "service_sample_unavailable")

    def test_malformed_identity_is_not_a_restart(self):
        self.services = self.services.replace("2026-03-01T04:05:06Z", "-", 1)
        with self.assertRaises(RuntimeError) as raised:
            self.idle()
        self.assertEqual(raised.exception.reason, "service_sample_unavailable")

    def test_import_clock_cannot_hide_a_bad_acknowledgement(self):
        for payload in (b"NaN", b"inf", b"0", b"PRIVATE"):
            self.stack.execute = Mock(return_value=payload)
            with self.subTest(payload=payload):
                with self.assertRaises(RuntimeError) as raised:
                    self.stack.clock()
                self.assertEqual(raised.exception.reason, "workload_clock")

    def test_process_failures_distinguish_state_identity_and_evidence(self):
        for old, new, reason in (
            ("media_fds 0", "media_fds 1", "media_descriptors"),
            ("oom 0", "oom 1", "cgroup_oom"), ("oom_kill 0", "oom_kill 1", "cgroup_oom_kill"),
            ("ticks 5000", "ticks 0", "process_sample_unavailable"),
            ("limit 2147483648", "limit 64", "memory_limit"),
        ):
            with self.subTest(reason=reason):
                self.change = (old, new)
                self.assertEqual(self.failure()["reason"], reason)
        self.change = None
        original = self.services
        for old, new, reason in (
            ("true", "false", "service_stopped"), (" 0 false", " 2 false", "service_restarted"),
            (" 0 false", " 0 true", "service_oom"),
        ):
            self.services = original.replace(old, new, 1)
            event = self.failure()
            self.assertEqual((event["reason"], event["role"]), (reason, "flodni"))
        self.services = original
        self.stack.control.return_value = metrics().replace("sessions_open 0", "sessions_open 9999999999999999999")
        event = self.failure(cycle=1 << 60)
        self.assertNotIn("observed", event)
        self.assertNotIn("cycle", event)

    def test_progress_during_scan_alone_cannot_prove_import_overlap(self):
        stack = self.stack
        stack.readers = {role: (role, 12, 4, "a" * 64) for role in ("torrent", "usenet")}
        stack.viewer = Mock(return_value="1.0 1.1\n2.0 2.2\n3.0 3.3\n" + "a" * 64 + "  -\n")
        stack.webhook = Mock()
        stack.compare_torrent = Mock()
        stack.compare_nzb = Mock()
        stack.assert_canary_silent = Mock()
        # The old runner used 2.5 for both end times. Only one window
        # contains a full read when the other worker finished at 1.8.
        for import_end, scan_end in ((1.8, 2.5), (2.5, 1.8)):
            stack.clock = Mock(side_effect=[1.5, 2.5])
            stack.import_torrent = Mock(return_value=(b"target", import_end))
            stack.import_nzb = Mock(return_value=import_end)
            stack.scan = Mock(return_value=(1.5, scan_end))
            with (
                self.subTest(import_end=import_end), patch.object(day.time, "sleep"),
                self.assertRaisesRegex(RuntimeError, "viewer progress") as raised,
            ):
                stack.workload(1)
            self.assertEqual(raised.exception.role, "torrent")
            self.assertEqual(raised.exception.reason, "viewer_progress_imports" if import_end == 1.8 else "viewer_progress_scan")

    def test_workload_propagates_import_scan_and_pressure_failures(self):
        for failing in ("import_torrent", "import_nzb", "compare_torrent", "compare_nzb", "pressure", ""):
            stack = self.stack
            stack.readers = {role: (role, 12, 4, "a" * 64) for role in ("torrent", "usenet")}
            stack.viewer = Mock(return_value="1.0 1.1\n2.0 2.2\n3.0 3.3\n" + "a" * 64 + "  -\n")
            stack.clock = Mock(side_effect=[1.5, 1.6, 2.5] * 2)
            stack.webhook = Mock()
            for name in ("compare_torrent", "compare_nzb", "import_torrent", "import_nzb", "assert_canary_silent"):
                setattr(stack, name, Mock(side_effect=RuntimeError() if name == failing else None))
            stack.import_torrent.return_value = (b"target", 1.8)
            stack.import_nzb.return_value = 2.4
            stack.control.return_value = metrics().replace("pressure 1", "pressure 0" if failing == "pressure" else "pressure 1")
            with self.subTest(failing=failing), patch.object(day.time, "sleep"):
                if failing:
                    with self.assertRaises(RuntimeError) as raised:
                        stack.workload(1)
                    self.assertEqual(raised.exception.reason, {
                        "import_torrent": "torrent_import", "import_nzb": "usenet_import",
                        "compare_torrent": "scan", "compare_nzb": "usenet_verification",
                        "pressure": "piece_pressure",
                    }[failing])
                else:
                    result = stack.workload(1)
                    self.assertEqual(result["imports"], 2)
                    self.assertEqual(set(result["viewers"]), {"torrent", "usenet"})
                    self.assertEqual(stack.webhook.call_count, 2)
                    for viewer in result["viewers"].values():
                        self.assertEqual(viewer["reads_during_scan"], 1)
                        self.assertEqual(viewer["reads_during_imports"], 1)
                    stack.workload(2)
                    for importer in (stack.import_torrent, stack.import_nzb):
                        first, second = importer.call_args_list
                        self.assertNotEqual(first.args[0], second.args[0])


class StackTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.stack = day.MixedStack(
            SimpleNamespace(core="core", bridge="bridge", seeder="seeder", enforce=False),
            Path(work.name),
        )

    def test_isolated_credentials_and_two_day_certificate_only_on_mixed_stack(self):
        stack = self.stack

        def command(*args):
            Path(args[-1]).touch()

        def docker(*args):
            if args[0] == "volume":
                return b"a" * 64
            if "new-token" in args:
                scopes = args[args.index("--scopes") + 1]
                return f'synthetic\n{{"scopes":"{scopes}"}}\n'.encode()
            return b""

        with (
            patch.object(day.run, "command", side_effect=command) as openssl,
            patch.object(day.run, "docker", side_effect=docker) as cli,
        ):
            for name in ("start_core", "start_bridge", "install_importer", "seed_torrent",
                         "import_torrent", "import_nzb", "assert_canary_silent"):
                setattr(stack, name, Mock())
            stack.import_torrent.return_value = (b"/video.mkv", 1.8)
            stack.execute = Mock(return_value=b"a" * 64)
            stack.torrent_reference = Mock(return_value=("fixture", (150 << 20) + 12345))
            stack.setup()
        self.assertEqual(day.run.Stack.certificate_days, 1)
        args = openssl.call_args.args
        self.assertEqual(args[args.index("-days") + 1], "2")
        provider = stack.work / "provider"
        self.assertEqual((provider / "observer").stat().st_mode & 0o777, 0o600)
        self.assertEqual(
            json.loads((provider / "tokens.json").read_text())["tokens"],
            [{"scopes": "library,upload"}, {"scopes": "metrics,webhook"}],
        )
        self.assertFalse((stack.work / "bridge" / "observer").exists())
        for invocation in cli.call_args_list:
            args = invocation.args
            if args[0] in ("volume", "network", "create", "run"):
                self.assertIn(stack.label, args)
            if args[0] == "network":
                self.assertIn("--internal", args)
            if args[0] in ("create", "run"):
                self.assertIn("--pull=never", args)
                self.assertIn("--log-driver=none", args)

    def test_matching_stale_destination_cannot_substitute_for_an_import(self):
        stack = self.stack
        stack.info_hash = "synthetic"
        stack.submit_torrent = Mock(return_value={})
        stack.submit_nzb = Mock(return_value={"storage": "folder"})
        stack.torrent_source = Mock(return_value="torrent")
        stack.nzb_source = Mock(return_value="news")
        stack.remove_torrent = Mock()
        stack.remove_nzb = Mock()
        stack.sab = Mock(return_value={"history": {"slots": []}})
        stack.clock = Mock(return_value=1.8)
        # Simulate the importer claiming success with the same old target.
        stack.import_media = Mock(return_value=b"unchanged")

        def missing(path):
            if path == "stale":
                raise RuntimeError("destination exists")

        stack.assert_missing = missing
        for importer, args in ((stack.import_torrent, ("stale",)), (stack.import_nzb, ("stale", "upgrade"))):
            with self.subTest(importer=importer.__name__), self.assertRaisesRegex(RuntimeError, "destination exists"):
                importer(*args)
        stack.import_media.assert_not_called()

    def test_import_moves_torrent_and_preserves_readonly_nzb_until_history_cleanup(self):
        stack = self.stack
        stack.info_hash = "synthetic"
        actions = Mock()
        stack.submit_torrent = Mock(return_value={"hash": "synthetic"})
        stack.submit_nzb = Mock(return_value={"storage": "folder"})
        stack.torrent_source = Mock(return_value="torrent")
        stack.nzb_source = Mock(return_value="news")
        stack.import_media = actions.link
        stack.clock = actions.clock
        actions.clock.return_value = 1.8
        stack.assert_missing = actions.missing
        stack.remove_torrent = actions.clear_movie
        stack.remove_nzb = actions.clear_news
        stack.sab = Mock(return_value={"history": {"slots": []}})
        stack.import_torrent("one")
        stack.import_nzb("two", "upgrade")
        self.assertEqual(
            actions.mock_calls,
            [call.missing("one"), call.link("torrent", "one"), call.clock(), call.missing("torrent"),
             call.clear_movie({"hash": "synthetic"}), call.missing("two"), call.link("news", "two"),
             call.clock(), call.clear_news({"storage": "folder"}), call.missing("folder")],
        )
        stack.sab.return_value["history"]["slots"].append({})
        with self.assertRaises(RuntimeError):
            stack.import_nzb("two", "upgrade")
        stack.nzb_source.side_effect = ("news", "changed")
        with self.assertRaises(RuntimeError):
            stack.import_nzb("two", "upgrade")
