"""Scripted Docker checks for the clean offline startup measurement."""

import contextlib
import io
import json
import unittest
from pathlib import Path
from unittest.mock import patch

import test_repair as fixture
from e2e import repair, startup_cache


class StartupCache(unittest.TestCase):
    def measure(
        self,
        *,
        reads=("2456", "1300"),
        before=None,
        first=None,
        second=None,
        failure=None,
        offline="false\nfalse",
        verify=False,
    ):
        runner = fixture.Repair()
        runner.setUp()
        runner.failure = failure
        runner.reads = iter(reads)
        runner.samples = iter(
            [
                fixture.metrics(),
                fixture.metrics() if before is None else before,
                fixture.metrics(262144) if first is None else first,
                fixture.metrics(262144) if second is None else second,
            ]
        )

        def docker(stage, *args, **kwargs):
            result = runner.fake(stage, *args, **kwargs)
            if stage == "config":
                settings = json.loads(Path(args[1]).read_text())
                self.assertEqual(
                    settings.get("verify_cache_blocks"), True if verify else None
                )
            if stage == "offline":
                return offline
            if stage == "offline read":
                script = args[-1]
                self.assertIn(repair.FIXTURE_PATH, script)
                self.assertIn("bs=131072 count=1 iflag=fullblock", script)
                self.assertNotIn("direct", script)
                self.assertIn('cmp -s -n 131072 "$out" /e2e/original', script)
                self.assertLess(
                    script.index("end=$EPOCHREALTIME"), script.index("cmp -s")
                )
            return result

        output = io.StringIO()
        try:
            with (
                patch.object(repair.cap, "docker", docker),
                contextlib.redirect_stdout(output),
                contextlib.redirect_stderr(output),
            ):
                result = startup_cache.measure("core", "seeder", verify=verify)
        finally:
            self.assertEqual(output.getvalue(), "")
            self.assertNotIn("change create", runner.stages)
            self.assertNotIn("mutate", runner.stages)
            self.assertIn("list network", runner.stages)
        self.assertEqual(runner.stages.count("restart"), 1)
        self.assertEqual(runner.stages.count("proof"), int(verify))
        self.assertEqual(runner.stages.count("offline read"), 2)
        self.assertLess(
            runner.stages.index("stop seeders"), runner.stages.index("restart")
        )
        return result

    def test_buffered_header_and_reopen(self):
        # Readahead can inflate the first sample and the kernel can serve a reopen.
        self.assertEqual(self.measure(), {"first_ms": 2.456, "reopen_ms": 1.3})
        self.assertEqual(self.measure(first=fixture.metrics(131072))["first_ms"], 2.456)

    def test_measurement_cannot_enable_mutation(self):
        with patch.object(repair.cap, "docker") as docker:
            with self.assertRaises(repair.cap.Failure):
                repair.run("core", "seeder", measure_clean=lambda _: {})
            docker.assert_not_called()

    def test_requires_offline_indexed_clean_head(self):
        for bad in (
            {"offline": "true\nfalse"},
            {"before": fixture.metrics(1)},
            {
                "before": fixture.metrics().replace(
                    'window="head"} 1', 'window="head"} 0'
                )
            },
            {"first": fixture.metrics(131071)},
            {"second": fixture.metrics(131072)},
            {"first": fixture.metrics(131072).replace("warmup_tail", "other")},
            {
                "second": fixture.metrics(262144).replace(
                    'fetch_block"} 0', 'fetch_block"} 1'
                )
            },
            {
                "first": fixture.metrics(131072).replace(
                    'racache_hit"} 0', 'racache_hit"} 1'
                )
            },
        ):
            with self.subTest(case=bad), self.assertRaises(repair.cap.Failure):
                self.measure(**bad)

    def test_rejects_extra_read_source(self):
        for stage, head, extra in (
            ("before", 0, 0),
            ("first", 262144, 1),
            ("second", 262144, 1),
        ):
            body = (
                fixture.metrics(head)
                + f'\nflodni_read_bytes_total{{source="other"}} {extra}'
            )
            with self.subTest(stage=stage), self.assertRaises(repair.cap.Failure):
                self.measure(**{stage: body})

    def test_rejects_bad_timings_and_unsafe_output(self):
        for bad in ("0", "-1", "1.5", "NaN", "60000001", "1234\nsensitive"):
            with self.subTest(timing=bad), self.assertRaises(repair.cap.Failure) as exc:
                self.measure(reads=("100", bad))
            self.assertNotIn("sensitive", str(exc.exception))

    def test_read_and_cleanup_failures_prevent_results(self):
        for failure in ("offline read", "list network"):
            with self.subTest(stage=failure), self.assertRaises(repair.cap.Failure):
                self.measure(failure=failure)

    def test_verified_leg_requires_proof_presence_at_restart(self):
        self.assertEqual(
            self.measure(verify=True), {"first_ms": 2.456, "reopen_ms": 1.3}
        )
        with (
            patch.object(
                repair.cap, "docker", side_effect=repair.cap.Failure("proof")
            ) as docker,
            self.assertRaises(repair.cap.Failure),
        ):
            startup_cache._measure_checked_headers("core")
        self.assertIn(".warmup.checks", docker.call_args.args[-1])
