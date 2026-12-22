"""Scripted Docker validation of strict offline, recovery and image transitions."""

import contextlib
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from e2e import capacity as cap
from e2e import repair, verify
from test_repair import FAILURE, HASH, metrics

IMAGES = ("private-current", "private-older", "private-source")
IDS = ["sha256:" + digit * 64 for digit in "abc"]
HEADER = 128 << 10


def counters(head=0, fetched=0):
    return (
        metrics(head)
        .replace('outcome="warmed"} 1', 'outcome="warmed"} 0')
        .replace('source="fetch_block"} 0', f'source="fetch_block"}} {fetched}')
    )


class Verification(unittest.TestCase):
    def setUp(self):
        self.stages = []
        self.failure = ""
        self.volumes = iter(digit * 64 for digit in "0123")
        self.cores = []
        self.settings = []
        self.samples = iter(
            [
                metrics(),
                counters(),
                counters(),
                counters(),
                counters(repair.HEAD - 4 * HEADER, 4 * HEADER),
                counters(),
                counters(repair.HEAD),
                counters(),
                counters(HEADER),
                counters(),
                counters(0, HEADER),
                counters(),
                counters(repair.HEAD),
                counters(),
                counters(repair.HEAD),
            ]
        )

    def docker(self, stage, *args, **kwargs):
        self.stages.append(stage)
        if stage == self.failure:
            raise cap.Failure("private-error")
        if stage == "image":
            return IDS[IMAGES.index(args[-1])] + " linux arm64"
        if stage == "network":
            self.assertIn("--internal", args)
            self.label = args[args.index("--label") + 1]
        if stage == "volume":
            self.assertIn(self.label, args)
            return next(self.volumes)
        if args[0] == "create":
            self.assertIn("--pull=never", args)
            self.assertIn(self.label, args)
            self.assertNotIn("-p", args)
            self.assertFalse(any(arg.startswith("/") and ":/" in arg for arg in args))
            if "--device" in args:
                self.cores.append((args[-1], args[args.index("--network") + 1]))
                for digit, name in zip("123", ("/state", "/cache", "/mnt/flodni-real")):
                    self.assertIn(digit * 64 + ":" + name, args)
            elif "repair-reseed" in args:
                self.assertIn("0" * 64 + ":/e2e:ro", args)
                self.assertIn("seeder", args)
        if stage == "config":
            self.settings.append(json.loads(Path(args[1]).read_text()))
        if stage == "source addresses":
            return "172.20.0.2\n172.20.0.3"
        if stage == "fixture":
            return HASH
        if stage == "failure log":
            return FAILURE
        if stage == "alive":
            return "true\ntrue"
        if stage == "metrics":
            return next(self.samples)
        if stage == "stopped":
            return "false 0"
        if stage == "deny":
            return "etimedout" if self.stages.count(stage) == 1 else "eio"
        if stage == "whole":
            return "original"
        if stage.startswith("list "):
            self.assertEqual(args[-1], "label=" + self.label)
        if args[0] == "wait":
            return "0"
        return ""

    def execute(self, args=IMAGES):
        output = io.StringIO()
        with (
            patch.object(cap, "docker", self.docker),
            contextlib.redirect_stdout(output),
            contextlib.redirect_stderr(output),
        ):
            status = verify.main(list(args))
        text = output.getvalue()
        for value in (HASH, "private-", "Flodni_E2E", *IDS):
            self.assertNotIn(value, text)
        return status, [json.loads(line) for line in text.splitlines()]

    def test_real_image_transitions_and_isolation(self):
        status, events = self.execute()
        self.assertEqual(status, 0)
        self.assertEqual(events[-1]["event"], "complete")
        self.assertEqual(
            [image for image, _ in self.cores], [IDS[1]] + [IDS[0]] * 6 + [IDS[1]]
        )
        self.assertEqual(
            [net == "none" for _, net in self.cores],
            [False, True, False, True, True, False, True, True],
        )
        self.assertEqual(
            [cfg.get("verify_cache_blocks", False) for cfg in self.settings],
            [False] + [True] * 6 + [False],
        )
        self.assertEqual(
            [cfg["warm_on_add"] for cfg in self.settings], [True] + [False] * 7
        )
        self.assertEqual(self.stages.count("upload"), 2)
        self.assertEqual(self.stages.count("deny"), 2)
        self.assertEqual(
            [e["error"] for e in events if e["event"] == "denied"], ["etimedout", "eio"]
        )
        self.assertIn("list network", self.stages)

    def test_failures_suppress_completion_and_clean_up(self):
        for stage in (
            "deny",
            "upload",
            "mutate",
            "neighbor",
            "check proof",
            "list container",
        ):
            with self.subTest(stage=stage):
                self.setUp()
                self.failure = stage
                code, events = self.execute()
                self.assertEqual(code, 1)
                self.assertEqual(events[-1]["event"], "failed")
                self.assertNotIn("complete", [event["event"] for event in events])
                self.assertIn("list network", self.stages)

    def test_arguments_and_image_identity(self):
        for args in (
            [],
            ("-unexpected", *IMAGES),
            (*IMAGES[:1], *IMAGES[:1], IMAGES[2]),
        ):
            self.assertNotEqual(self.execute(args)[0], 0)
            self.assertNotIn("network", self.stages)

    def test_only_exact_failed_reads_with_no_output_are_denials(self):
        stub = """
path=fixture
dd() {
    printf '%s' "$payload" >denied
    printf '%s\\n' "$message" >&2
    return "$code"
}
message=$1 code=$2 payload=$3
"""
        script = stub + verify.DENY.removeprefix(repair.FIXTURE_PATH).replace(
            "/tmp/", "./"
        )
        eio = "dd: error reading 'fixture': Input/output error"
        deadline = "dd: error reading 'fixture': Connection timed out"
        for message, code, payload, expected in (
            (eio, "1", "", "eio"),
            (deadline, "1", "", "etimedout"),
            (deadline, "124", "", ""),
            (deadline, "0", "", ""),
            (deadline, "1", "partial", ""),
            (eio.replace("reading", "opening"), "1", "", ""),
            (eio.replace("fixture", "other"), "1", "", ""),
            (eio.replace("Input/output error", "Permission denied"), "1", "", ""),
            (eio + "\nextra", "1", "", ""),
        ):
            with (
                self.subTest(message=message, code=code, payload=payload),
                tempfile.TemporaryDirectory() as tmp,
            ):
                proc = subprocess.run(
                    ["bash", "-ec", script, "bash", message, code, payload],
                    cwd=tmp,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc.returncode == 0, bool(expected))
                self.assertEqual(proc.stdout.strip(), expected)

    def test_read_sources_and_denial(self):
        for invalid in (
            counters(HEADER),
            counters(0, 1),
            counters(HEADER, HEADER),
            metrics(HEADER),
            counters(0, HEADER).replace("warmup_tail", "other"),
        ):
            with self.assertRaises(cap.Failure):
                verify.sources(invalid, HEADER, HEADER)
        for script in (verify.DENY, verify.NEIGHBOR, verify.MUTATE, verify.CHECK):
            subprocess.run(["bash", "-n"], input=script, text=True, check=True)
        self.assertIn("Input/output error", verify.DENY)
        self.assertIn("! -s", verify.DENY)
        self.assertIn(repair.MUTATE, verify.MUTATE)
        self.assertIn("cmp -s", verify.CHECK)
