"""Run the reconnect driver against synthetic markers and a scripted Docker CLI."""

import contextlib
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import test_capacity as fixture
from e2e import capacity as cap
from e2e import reconnect

CORE, SEEDER = ("sha256:" + c * 64 for c in "ab")
CLI = ["private-core", "private-source", "--hold-ms", "2000", "--playback", "confirmed", "--redial", "on"]


def counters(redials=0, matched=0, unmatched=0, timeouts=0):
    return [
        f"flodni_fuse_read_timeouts_total {timeouts}",
        f"flodni_engine_peer_redials_total {redials}",
        f'flodni_playback_webhooks_received_total{{matched="true"}} {matched}',
        f'flodni_playback_webhooks_received_total{{matched="false"}} {unmatched}',
    ]


def markers(hold=2000, confirmed=True):
    times = {
        "viewer.cut": 1, "viewer.seek": 2, "source.held": 10, "viewer.release": hold + 15,
        "source.resumed": hold + 16, "viewer.received": hold + 30, "source.served": hold + 31,
    }
    if confirmed:
        times["viewer.confirmed"] = 0
    return times


class Reconnect(unittest.TestCase):
    def setUp(self):
        self.runner = fixture.Runner()
        self.runner.setUp()
        self.cli = CLI.copy()
        self.images = {CLI[0]: CORE + " linux arm64", CLI[1]: SEEDER + " linux arm64"}
        self.reader = fixture.mixed_sample("mixed-cut")
        self.before = counters()
        self.after = counters(1, 1)
        self.times = markers()
        self.snapshots = 0
        self.stages = []

    def docker(self, stage, *args, **kwargs):
        self.stages.append(stage)
        if stage == "image":
            self.assertEqual(args[:2], ("image", "inspect"))
            return self.images[args[-1]]
        if stage == "snapshot":
            self.snapshots += 1
            if self.snapshots % 2:
                return "\n".join(self.before)
            stamps = [f"{name} {1700000000000 + ms}" for name, ms in self.times.items()]
            return "\n".join(self.after + stamps)
        if stage in ("core create", "source create"):
            self.assertIn("--pull=never", args)
            self.assertIn(CORE if stage == "core create" else SEEDER, args)
            self.assertFalse(any(value.startswith("CAPACITY_CUT_") for value in args))
        if stage == "read":
            self.assertIn("CAPACITY_CASE=mixed-cut", args)
            self.assertIn("CAPACITY_CUT_HOLD_MS=" + self.cli[3], args)
            self.assertIn("CAPACITY_CUT_PLAYBACK=" + self.cli[5], args)
            self.runner.fake(stage, *args, **kwargs)
            return json.dumps(self.reader)
        return self.runner.fake(stage, *args, **kwargs)

    def run_case(self, expected=1):
        output = io.StringIO()
        with (patch.object(cap, "docker", self.docker), contextlib.redirect_stdout(output),
              contextlib.redirect_stderr(output)):
            code = reconnect.main(self.cli)
        text = output.getvalue()
        self.assertEqual(code, expected, text)
        for private in ("private-", CORE, SEEDER, "/e2e", "flodni-capacity-", "1700000000"):
            self.assertNotIn(private, text)
        events = [json.loads(line) for line in text.splitlines()]
        self.assertEqual(events[-1]["event"], "failed" if expected else "summary")
        if expected:
            self.assertNotIn("summary", text)
        for resource in ("container", "volume", "network"):
            self.assertEqual(self.stages.count("list " + resource), self.stages.count("network"))
        return events

    def test_confirmed_uses_fresh_stacks_and_reports_verified_observations(self):
        self.cli.extend(["--repeats", "3"])
        rows = self.run_case(0)
        self.assertEqual([row["event"] for row in rows], ["case"] * 3 + ["summary"])
        self.assertEqual([row["repeat"] for row in rows[:-1]], [1, 2, 3])
        self.assertEqual(self.stages.count("image"), 2)
        self.assertEqual(self.stages.count("network"), 3)
        self.assertEqual(self.snapshots, 6)
        self.assertEqual(rows[-1], {"event": "summary", "requested_hold_ms": 2000, "repeats": 3,
                                   "redial": "on", "playback": "confirmed"})
        row = rows[0]
        self.assertEqual(row["outcome"], "verified")
        self.assertEqual(row["delta"], {"fuse_read_timeouts": 0, "peer_redials": 1,
                                        "webhooks_matched": 1, "webhooks_unmatched": 0})
        self.assertEqual(row["markers"], dict.fromkeys(self.times, True))
        self.assertEqual((row["held_to_release_ms"], row["held_to_resume_ms"]), (2005, 2006))
        self.assertEqual((row["hold_ms"], row["seek_ms"]), (2001, 2002))
        self.assertEqual(row["bytes"], dict.fromkeys("ABCD", 192 * 131072))
        self.assertEqual(row["during_hold"], dict.fromkeys("ABC", 2))
        self.assertEqual(row["stalls"], dict.fromkeys("ABC", 0))

    def test_four_second_unconfirmed_no_redial_requires_matching_evidence(self):
        self.cli[3], self.cli[5], self.cli[7] = "4000", "unconfirmed", "off"
        self.reader.update(hold_ms=4000)
        self.reader["viewers"][3]["seek_ms"] = 4002
        self.after = counters()
        self.times = markers(4000, False)
        row, summary = self.run_case(0)
        self.assertEqual(summary["repeats"], 1)
        self.assertFalse(row["markers"]["viewer.confirmed"])
        self.assertNotIn("redial_dropped_peer", self.runner.configs[0])
        self.times["viewer.confirmed"] = 0
        self.run_case()
        del self.times["viewer.confirmed"]
        self.after = counters(matched=1)
        self.run_case()

    def test_invalid_cli_and_image_aliases_do_not_start_a_stack(self):
        for args in ([], CLI[:-2], [*CLI, "--playback", "unconfirmed"], [*CLI, "--repeats", "0"],
                     ["-unsafe", *CLI[1:]], [*CLI[:3], "3000", *CLI[4:]], [*CLI[:5], "private-arg", *CLI[6:]],
                     [*CLI[:-1], "yes"], [*CLI, "--hold", "2000"]):
            self.cli = args
            self.run_case(2)
        self.assertFalse(self.stages)
        self.cli = CLI.copy()
        for image in (CORE + " linux arm64", SEEDER + " linux amd64", SEEDER + " windows arm64",
                      "private-invalid", SEEDER + " linux arm64\nprivate-extra"):
            self.images[CLI[1]] = image
            self.run_case()
        self.assertNotIn("network", self.stages)

    def test_stale_markers_and_counter_baseline_are_rejected_before_read(self):
        for bad in (counters() + ["viewer.seek 1700000000000"], counters(1), counters(matched=1),
                    counters(timeouts=1), counters()[:-1]):
            self.before = bad
            self.snapshots = 0
            self.run_case()
        self.assertNotIn("read", self.stages)

    def test_no_success_with_ambiguous_counters_timeout_or_mismatched_playback(self):
        for bad in (counters(1, 1, timeouts=1), counters(1, 1, unmatched=1), counters(1, 2), counters(1),
                    counters(0, 1), counters(1, 1)[:-1], counters(1, 1) * 2, counters(-1, 1),
                    counters(1 << 63, 1), counters("private-invalid", 1), counters(1, 1) + ["private-field 1"]):
            self.after = bad
            self.run_case()

    def test_every_marker_required_and_durations_must_fit_the_marker_spans(self):
        for name in markers():
            self.times = markers()
            del self.times[name]
            self.run_case()
        for key, value in (("viewer.confirmed", 2), ("viewer.cut", 5), ("source.held", 0),
                           ("viewer.release", 1900), ("source.resumed", 2000),
                           ("source.served", 2020), ("viewer.received", 1000)):
            self.times = markers()
            self.times[key] = value
            self.run_case()
        self.times = markers()
        self.reader["viewers"][3]["seek_ms"] = 3000
        self.run_case()
        self.cli[3] = "4000"
        self.times = markers(4000)
        self.run_case()

    def test_two_second_case_must_stay_below_redial_delay_on_both_clocks(self):
        for hold, resume, status in ((2999.999, 2999, 0), (3000, 2999, 1),
                                     (2001, 3000, 1), (3001, 3005, 1)):
            with self.subTest(hold=hold, resume=resume):
                self.times = markers(3100)
                self.times["viewer.seek"] = self.times["source.held"]
                self.times["viewer.release"] = 10 + resume - 1
                self.times["source.resumed"] = 10 + resume
                self.reader["hold_ms"] = hold
                self.reader["viewers"][3]["seek_ms"] = 3100
                row = self.run_case(status)[0]
                self.assertEqual(row["hold_ms"], hold)
                self.assertEqual(row["held_to_resume_ms"], resume)
                self.assertEqual(row["seek_ms"], 3100)
                if status:
                    self.assertEqual(row["outcome"], "inconclusive")
                    self.assertEqual(row["reason"], "short_hold_overrun")

    def test_peer_drain_counts_towards_short_case_even_if_the_read_fails(self):
        # The seeder only writes source.held after draining the old peer.
        for elapsed, failed_read in ((2999, False), (3000, False), (3001, True)):
            with self.subTest(elapsed=elapsed, failed_read=failed_read):
                self.times = markers()
                drain = elapsed - (self.times["source.resumed"] - self.times["viewer.seek"])
                for key in ("source.held", "viewer.release", "source.resumed", "viewer.received", "source.served"):
                    self.times[key] += drain
                if failed_read:
                    self.runner.read_error = "read viewer D: read 49: read error"
                    del self.times["viewer.received"], self.times["source.served"]
                row = self.run_case(0 if elapsed < 3000 else 1)[0]
                self.assertEqual(row["seek_to_resume_ms"], elapsed)
                self.assertEqual(row["held_to_resume_ms"], 2006)
                if failed_read:
                    self.assertEqual(row["read_outcome"], "read viewer D: read 49: read error")
                else:
                    self.assertEqual(row["hold_ms"], 2001)
                if elapsed >= 3000:
                    self.assertEqual(row["outcome"], "inconclusive")
                    self.assertEqual(row["reason"], "short_hold_overrun")

    def test_longer_hold_is_a_minimum(self):
        self.cli[3] = "4000"
        self.times = markers(4500)
        self.reader["hold_ms"] = 4500
        self.reader["viewers"][3]["seek_ms"] = 4510
        row, _ = self.run_case(0)
        self.assertEqual((row["hold_ms"], row["held_to_resume_ms"]), (4500, 4506))

    def test_overrun_after_failed_read_retains_reader_evidence(self):
        self.times = markers(3100)
        self.runner.read_error = "read viewer D: read 49: read error"
        row, = self.run_case()
        self.assertEqual(row["outcome"], "inconclusive")
        self.assertEqual(row["reason"], "short_hold_overrun")
        self.assertEqual(row["read_outcome"], "read viewer D: read 49: read error")
        self.assertEqual(row["held_to_resume_ms"], 3106)
        self.assertNotIn("hold_ms", row)

    def test_fixed_progress_and_early_seek_failures_are_distinguishable(self):
        for reason in ("read viewer A: insufficient reads during outage",
                       "read viewer C: insufficient reads during outage",
                       "read viewer D: seek completed before release",
                       "read viewer D: seek did not span source hold"):
            with self.subTest(reason=reason):
                self.runner.read_error = reason
                row, = self.run_case()
                self.assertEqual(row["outcome"], reason)
                self.runner.read_error = reason + " private-error"
                row, = self.run_case()
                self.assertEqual(row["outcome"], "batch_failed")

    def test_marker_granularity_does_not_weaken_monotonic_minimum(self):
        self.times["viewer.release"] = 10 + 2001 - 5
        self.times["source.resumed"] = 10 + 2002 - 5
        self.times["viewer.received"] = 10 + 2002 - 5
        self.run_case(0)
        self.times["viewer.release"] -= 1
        self.run_case()
        self.times = markers(4000)
        self.reader["viewers"][3]["seek_ms"] = 4002
        self.cli[3] = "4000"
        self.reader["hold_ms"] = 3999.999
        self.run_case()

    def test_image_helper_rejects_wrong_count_and_options_before_inspecting(self):
        with patch.object(cap, "docker") as inspect:
            for refs in ([CLI[0]], CLI[:3], ["--private", "seeder"], ["", "seeder"]):
                with self.assertRaises(cap.Failure):
                    cap.local_image_ids(refs, 2)
            inspect.assert_not_called()

    def test_old_default_reader_must_also_acknowledge_unconfirmed_mode(self):
        self.cli[5] = "unconfirmed"
        self.after = counters(1)
        self.times = markers(confirmed=False)
        self.run_case(0)
        del self.times["viewer.cut"]
        self.run_case()

    def test_partial_or_malformed_reader_never_publishes_success(self):
        for field in ({"during_hold": 1}, {"bytes": 1}, {"id": "private-viewer"}, {"first_ms": False}):
            self.reader = fixture.mixed_sample("mixed-cut")
            self.reader["viewers"][0].update(field)
            self.run_case()
        self.assertEqual(self.snapshots, 8)

    def test_tail_read_failure_keeps_snapshot_and_stops_before_next_repeat(self):
        self.cli.extend(["--repeats", "3"])
        self.runner.read_error = "read viewer D: read 49: read error"
        del self.times["source.served"], self.times["viewer.received"]
        self.after = counters(1, 1, timeouts=1)
        row, = self.run_case()
        self.assertEqual(row["outcome"], "read viewer D: read 49: read error")
        self.assertEqual(row["held_to_resume_ms"], 2006)
        self.assertEqual(row["delta"]["fuse_read_timeouts"], 1)
        self.assertFalse(row["markers"]["viewer.received"])
        self.assertEqual(self.snapshots, 2)
        self.assertLess(self.stages.index("read"), len(self.stages) - 1 - self.stages[::-1].index("snapshot"))
        self.assertLess(self.stages.index("snapshot", self.stages.index("read")), self.stages.index("list container"))

    def test_unknown_reader_errors_and_cleanup_failures_are_sanitized(self):
        self.runner.read_error = "read viewer D: read 49: read error private-error"
        row, = self.run_case()
        self.assertEqual(row["outcome"], "batch_failed")
        self.runner.failure = "cleanup volume"
        row, = self.run_case()
        self.assertEqual(row["stage"], "cleanup")
        self.assertNotIn("verified", row.values())

    def test_marker_script_checks_mode_bytes_and_does_not_follow_symlinks(self):
        with tempfile.TemporaryDirectory() as work:
            script = 'date() { :; }; ' + reconnect.MARKERS_SCRIPT.replace("/e2e/", "./")
            marker = Path(work) / "viewer.cut"
            for value in ("2000 confirmed", "2000 confirmed\n", "2000 unconfirmed", "4000 confirmed", ""):
                marker.write_text(value)
                result = subprocess.run(["bash", "-ec", script, "--", "2000", "confirmed"],
                                        cwd=work, capture_output=True, timeout=2, check=False)
                self.assertEqual(result.returncode == 0, value == "2000 confirmed")
            marker.write_text("2000 confirmed")
            (Path(work) / "viewer.seek").write_text("1")
            (Path(work) / "source.served").symlink_to("viewer.seek")
            result = subprocess.run(["bash", "-ec", script, "--", "2000", "confirmed"],
                                    cwd=work, capture_output=True, timeout=2, check=False)
            self.assertNotEqual(result.returncode, 0)
