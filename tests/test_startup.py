"""Paired startup comparison with a scripted Docker CLI and synthetic reports."""

import contextlib
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from e2e import capacity as cap
from e2e import startup
from test_capacity import mixed_sample

BASE, CANDIDATE, SEEDER = ("sha256:" + letter * 64 for letter in "abc")
IMAGES = ["private-base", "private-candidate", "private-seeder"]
METRICS = {
    "movie_first_ms": 34, "movie_reopen_ms": 0.25, "resume_ms": 13, "seek_ms": 2002,
    "tv_first_ms": 3.1, "tv_reopen_ms": 1.2, "cache_first_ms": 1, "cache_reopen_ms": 2,
}


class Startup(unittest.TestCase):
    def setUp(self):
        self.images = dict(zip(IMAGES, [image + " linux arm64" for image in (BASE, CANDIDATE, SEEDER)]))
        self.stages = []
        self.labels = []
        self.failure = None
        self.error = cap.Failure("private-error")
        data = mixed_sample("mixed-baseline")
        data["viewers"][1]["first_ms"] = 13
        self.reader = json.dumps(data)
        self.tv = "3100 1200"
        self.volume = "d" * 64
        self.cache = {"first_ms": 1, "reopen_ms": 2}

    def docker(self, stage, *args, **kwargs):
        self.stages.append(stage)
        if stage == "network":
            self.assertIn("--internal", args)
            self.labels.append(args[args.index("--label") + 1])
        if stage == self.failure:
            raise self.error
        if stage == "image":
            self.assertEqual(args[:2], ("image", "inspect"))
            return self.images[args[-1]]
        if stage == "volume":
            return self.volume
        if args[0] == "create":
            self.assertIn("--pull=never", args)
            self.assertIn(self.labels[-1], args)
            self.assertNotIn("-p", args)
            self.assertFalse(any(arg.startswith("/") and ":/" in arg for arg in args))
            if "--device" in args:
                self.assertIn(args[-1], (BASE, CANDIDATE))
                self.assertIn("--cpus=3", args)
                self.assertIn("--memory=3g", args)
            else:
                self.assertIn(SEEDER, args)
                self.assertIn("--cpus=2", args)
                self.assertIn("--memory=2g", args)
                self.assertIn(args[args.index("-mode") + 1], ("capacity-source", "replacement"))
        if stage == "config":
            config = json.loads(Path(args[1]).read_text())
            self.assertFalse(config["pump_on_open"] or config["warm_on_add"] or config["telemetry"])
            self.assertEqual(config["read_ahead_budget_mb"], 2048)
        if stage == "alive":
            return "true\ntrue"
        if stage == "ready":
            return "ready"
        if stage == "read":
            self.assertIn("CAPACITY_CASE=mixed-baseline", args)
            self.assertIn("capacity-read", args)
            return self.reader
        if stage == "served":
            for marker in ("source.served", "source.held", "source.resumed", "viewer.received"):
                self.assertIn(marker, args[-1])
        if stage == "tv read":
            self.assertNotIn("go-b", args[-1])
            return self.tv
        if stage.startswith("list "):
            self.assertEqual(args[-1], "label=" + self.labels[-1])
        self.assertNotIn(stage, ("memory", "metrics"))
        return ""

    def execute(self, *args):
        output = io.StringIO()
        original = cap.CONFIG
        with (patch.object(cap, "docker", self.docker),
              patch.object(startup.startup_cache, "measure", return_value=self.cache) as cache,
              contextlib.redirect_stdout(output), contextlib.redirect_stderr(output)):
            code = startup.main([*IMAGES, *args])
        self.assertIs(cap.CONFIG, original)
        self.assertTrue(cap.CONFIG["pump_on_open"])
        self.assertEqual(cap.CONFIG["read_ahead_budget_mb"], 64)
        text = output.getvalue()
        for unsafe in ("private-", BASE, CANDIDATE, SEEDER, "Flodni_E2E"):
            self.assertNotIn(unsafe, text)
        events = [json.loads(line) for line in text.splitlines()]
        return code, events, [call.args for call in cache.call_args_list]

    def test_smoke_requires_all_six_fresh_stacks_and_only_fixed_metrics(self):
        code, events, calls = self.execute("--pairs", "1")
        self.assertEqual(code, 0)
        self.assertEqual(calls, [(BASE, SEEDER), (CANDIDATE, SEEDER)])
        self.assertEqual(len(set(self.labels)), 4)  # cache stacks mocked at measure()
        for resource in ("container", "volume", "network"):
            self.assertEqual(self.stages.count("list " + resource), 4)
        self.assertEqual(self.stages.count("served"), 2)
        self.assertEqual(self.stages.count("tv read"), 2)
        self.assertEqual(events[0], {"event": "pair", "pair": 1, "first": "base",
                                    "base": METRICS, "candidate": METRICS,
                                    "delta": dict.fromkeys(METRICS, 0)})
        self.assertEqual(events[1]["event"], "summary")
        self.assertEqual(events[1]["pairs"], 1)
        self.assertEqual(events[1]["metrics"].keys(), METRICS.keys())

    def test_default_alternates_and_summarizes_paired_differences(self):
        # The p95 of differences is not the difference of the two p95s.
        values = iter(range(1, 21))

        def cached(core, seeder):
            return {"first_ms": next(values), "reopen_ms": 2}

        with patch.object(startup.startup_cache, "measure", side_effect=cached) as cache, \
                patch.object(cap, "docker", self.docker), contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertEqual(startup.main(IMAGES), 0)
        rows = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual([row["pair"] for row in rows[:-1]], list(range(1, 11)))
        self.assertEqual([row["first"] for row in rows[:-1]], ["base", "candidate"] * 5)
        self.assertEqual([call.args[0] for call in cache.call_args_list], [BASE, CANDIDATE, CANDIDATE, BASE] * 5)
        self.assertEqual([row["delta"]["cache_first_ms"] for row in rows[:-1]], [1, -1] * 5)
        self.assertEqual(rows[-1]["metrics"]["cache_first_ms"], {
            "base": {"median": 10.5, "p95": 20}, "candidate": {"median": 10.5, "p95": 19},
            "delta": {"median": 0, "p95": 1},
        })

    def test_cli_and_image_preflight_reject_unsafe_or_incomparable_inputs(self):
        for args in ([], ["-bad", *IMAGES[1:]], [*IMAGES, "--pairs", "2"], [*IMAGES, "--x", "private-error"]):
            with self.subTest(args=args), patch.object(cap, "docker") as docker, \
                    contextlib.redirect_stdout(io.StringIO()) as out, contextlib.redirect_stderr(out):
                self.assertNotEqual(startup.main(args), 0)
                docker.assert_not_called()
                self.assertNotIn("private-", out.getvalue())
        for inspect in (BASE + " linux arm64", SEEDER + " linux arm64", CANDIDATE + " windows arm64",
                        CANDIDATE + " linux amd64", "private-error linux arm64", CANDIDATE + " linux arm64\nextra"):
            self.images[IMAGES[1]] = inspect
            self.assertNotEqual(self.execute("--pairs", "1")[0], 0)
            self.assertNotIn("network", self.stages)

    def test_rejects_partial_or_unverified_reader(self):
        for bad in (self.reader.replace('"first_ms": 13', '"first_ms": 0'),
                    self.reader.replace('"bytes": 25165824', '"bytes": 1'),
                    self.reader.replace('"scan_bytes":', '"scan_bytes": 1, "scan_bytes":'),
                    self.reader.replace('"cold_ms": 34', '"cold_ms": NaN'), "private-error"):
            self.reader = bad
            self.assert_failure()

    def test_no_success_after_interruption_or_missing_proof_or_cleanup(self):
        for stage in ("network", "read", "served", "tv ready", "tv read", "list container", "list network"):
            with self.subTest(stage=stage):
                self.setUp()
                self.failure = stage
                if stage == "tv read":
                    self.error = KeyboardInterrupt()
                self.assert_failure()
                for resource in ("container", "volume", "network"):
                    self.assertIn("list " + resource, self.stages)

    def assert_failure(self):
        code, events, _ = self.execute("--pairs", "1")
        self.assertNotEqual(code, 0)
        self.assertEqual([event["event"] for event in events], ["failed"])

    def test_interrupted_cleanup_rediscovers_by_exact_label_and_fails_the_pair(self):
        for interrupt in ("list container", "cleanup container", "cleanup volume", "cleanup network"):
            with self.subTest(stage=interrupt):
                self.setUp()
                original = self.docker

                def interrupted(stage, *args, **kwargs):
                    result = original(stage, *args, **kwargs)
                    if stage == interrupt and self.stages.count(stage) == 1:
                        raise KeyboardInterrupt("private-error")
                    if stage.startswith("list "):
                        return "owned"
                    if stage.startswith("cleanup "):
                        self.assertEqual(args[-1], "owned")
                    return result

                with patch.object(self, "docker", interrupted):
                    code, events, _ = self.execute("--pairs", "1")
                self.assertEqual(code, 1)
                self.assertEqual(events, [{"event": "failed", "stage": "cleanup"}])
                self.assertEqual(len(self.labels), 1)
                self.assertEqual(self.stages.count("list container"), 2)
                for resource in ("container", "volume", "network"):
                    self.assertIn("cleanup " + resource, self.stages)

    def test_cleanup_retry_is_bounded_and_still_attempts_later_resources(self):
        commands = []

        def interrupt(stage, *args):
            commands.append(stage)
            if stage == "cleanup container":
                raise KeyboardInterrupt("private-error")
            return "owned"

        with patch.object(cap, "docker", interrupt), self.assertRaises(cap.Failure) as failure:
            cap.cleanup("flodni.test=private-label")
        self.assertEqual(commands.count("cleanup container"), 2)
        self.assertIn("cleanup volume", commands)
        self.assertIn("cleanup network", commands)
        self.assertNotIn("private-", str(failure.exception))

    def test_cleanup_failure_has_its_own_stage_and_normal_errors_are_not_retried(self):
        self.failure = "list volume"
        code, events, _ = self.execute("--pairs", "1")
        self.assertEqual(code, 1)
        self.assertEqual(events, [{"event": "failed", "stage": "cleanup"}])
        self.assertEqual(self.stages.count("list volume"), 1)
        self.assertIn("list network", self.stages)

    def test_later_failure_preserves_completed_pair_without_a_summary(self):
        results = [self.cache, self.cache, self.cache, cap.Failure("private-error")]
        with (patch.object(startup.startup_cache, "measure", side_effect=results),
              patch.object(cap, "docker", self.docker), contextlib.redirect_stdout(io.StringIO()) as out):
            self.assertEqual(startup.main(IMAGES), 1)
        rows = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual([row["event"] for row in rows], ["pair", "failed"])
        self.assertEqual(rows[1], {"event": "failed", "stage": "cache"})

    def test_delivery_proof_requires_complete_single_byte_markers(self):
        proof = "sleep() { :; }; " + startup.SERVED.replace("/e2e/", "./")
        for value in (None, "1", "1\n", "0"):
            with self.subTest(value=value), tempfile.TemporaryDirectory() as work:
                for name in ("source.held", "source.resumed", "viewer.received"):
                    (Path(work) / name).write_text("1")
                if value is not None:
                    (Path(work) / "source.served").write_text(value)
                check = subprocess.run(["bash", "-ec", proof], cwd=work, capture_output=True,
                                       timeout=2, check=False)
                self.assertEqual(check.returncode == 0, value == "1")

    def test_tv_rejects_a_bind_mount_instead_of_a_generated_volume(self):
        self.volume = "/private-path"
        with patch.object(cap, "docker", self.docker), self.assertRaises(cap.Failure):
            startup.tv(BASE, SEEDER)
        self.assertNotIn("core create", self.stages)
        self.assertIn("list volume", self.stages)

    def test_tv_proof_checks_and_invalid_timings(self):
        read = startup.TV_READ
        subprocess.run(["bash", "-n"], input=read, text=True, check=True)
        for required in ("cmp -s - /e2e/a.path", "realpath -e", "31461601", "sha256sum --check",
                         "Flodni_E2E_S01E01_", "/mnt/flodni-virtual/", "tv/Flodni_E2E (2026)"):
            self.assertIn(required, read)
        self.assertEqual(read.count("iflag=fullblock"), 2)
        self.assertEqual(read.count("cmp -s -n 131072"), 2)
        self.assertEqual(read.split("first=$EPOCHREALTIME")[0].count("mktemp /dev/shm/"), 2)
        for bad in ("0 1000", "1 -1", "2000", "1000 2000 private-error", "1.5 2"):
            self.tv = bad
            self.assert_failure()

    def test_cache_requires_exact_finite_positive_measurements(self):
        for value in (None, {}, {"first_ms": 5}, dict(self.cache, extra="private-error"),
                      *(dict(self.cache, first_ms=n) for n in (False, 0, -1, "1", float("inf"), float("nan")))):
            self.cache = value
            self.assert_failure()

    def test_strict_cache_only_on_candidate_and_same_binary_allowed(self):
        for candidate in IMAGES[:2]:
            with (patch.object(cap, "docker", self.docker),
                  patch.object(startup.startup_cache, "measure", return_value=self.cache) as cache,
                  contextlib.redirect_stdout(io.StringIO()) as output):
                self.assertEqual(startup.main([IMAGES[0], candidate, IMAGES[2],
                                               "--pairs", "1", "--verify-candidate"]), 0)
            self.assertEqual([call.kwargs for call in cache.call_args_list],
                             [{}, {"verify": True}])
            self.assertTrue(json.loads(output.getvalue().splitlines()[-1])["verify_candidate"])
