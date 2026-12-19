"""Synthetic Core startup failures must never expose Docker output."""

import contextlib
import io
import subprocess
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from bridge.e2e import run


class CoreReadinessChecks(unittest.TestCase):
    def setUp(self):
        self.stack = run.Stack(SimpleNamespace(core="synthetic"), Path("."))
        self.stack.core_state = self.stack.core_source = "test"
        self.stack.stage = self.stack.library = "test"

    def test_exit_only_reports_fixed_categories(self):
        private = b"private-canary\xff"
        cases = [
            (b"Missing required config file at ", "config_missing"),
            (
                b"flodni: refusing to start: config file /config.json does not parse: ",
                "config_parse",
            ),
            (b"[Auth] refusing to start: auth_tokens_file ", "auth_token_file"),
            (
                b"[Usenet] refusing to start: Usenet requires control API authentication",
                "usenet_auth",
            ),
            (
                b"[Usenet] refusing to start: cannot reserve usenet under the mount",
                "usenet_mount_conflict",
            ),
            (
                b"[Usenet] refusing to start: FLODNI_USENET_CONFIG and the Usenet catalog",
                "usenet_paths",
            ),
            (b"[Usenet] degraded\nFUSE mount failed", "fuse_mount"),
            (b"Error open bboltDB: ", "state_bbolt"),
            (b"BTS.Connect() error!", "engine_connect"),
            (b"panic: ", "panic"),
            (b"[Usenet] degraded", "unexpected"),
            (subprocess.TimeoutExpired(private, 5, output=private), "logs_unavailable"),
        ]
        for marker, category in cases:
            with self.subTest(category=category):
                logs = marker
                if isinstance(marker, bytes):
                    logs = subprocess.CompletedProcess(
                        private, 0, stdout=private, stderr=marker + private
                    )
                responses = [
                    subprocess.CompletedProcess(private, 1, stderr=private),
                    subprocess.CompletedProcess(private, 0, stdout=b"exited\n"),
                    logs,
                ]
                output = io.StringIO()
                with (
                    patch.object(self.stack, "start"),
                    patch.object(run.subprocess, "run", side_effect=responses) as call,
                    patch.object(
                        run.time,
                        "sleep",
                        side_effect=AssertionError("retried a dead Core"),
                    ),
                    contextlib.redirect_stdout(output),
                    contextlib.redirect_stderr(output),
                    self.assertRaises(RuntimeError) as raised,
                ):
                    self.stack.start_core()
                self.assertEqual(
                    str(raised.exception),
                    f"Flodni exited before readiness ({category})",
                )
                self.assertEqual(output.getvalue(), "")
                self.assertIsNone(raised.exception.__context__)
                args, kwargs = call.call_args
                self.assertEqual(
                    args[0],
                    ("docker", "logs", "--tail", "100", self.stack.name("flodni")),
                )
                self.assertTrue(kwargs["capture_output"])
                self.assertLessEqual(kwargs["timeout"], 5)

    def test_running_core_still_waits_for_healthcheck_and_mount(self):
        for state in (b"running", b"", subprocess.TimeoutExpired("inspect", 5)):
            with self.subTest(state=state):
                inspection = state
                if isinstance(state, bytes):
                    inspection = subprocess.CompletedProcess([], 0, stdout=state)
                responses = [
                    subprocess.CompletedProcess([], 1),
                    inspection,
                    subprocess.CompletedProcess([], 0),
                ]
                with (
                    patch.object(self.stack, "start"),
                    patch.object(self.stack, "execute") as mount,
                    patch.object(run.subprocess, "run", side_effect=responses) as call,
                    patch.object(run.time, "sleep") as pause,
                ):
                    self.stack.start_core()
                self.assertEqual(
                    [c.args[0][1] for c in call.call_args_list],
                    ["exec", "inspect", "exec"],
                )
                pause.assert_called_once_with(0.5)
                mount.assert_called_once()
