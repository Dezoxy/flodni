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
            (b"FUSE mount failed err=permission denied", "fuse_permission"),
            (b"FUSE mount failed err=Operation not permitted", "fuse_permission"),
            (b"FUSE mount failed err=device or resource busy", "fuse_busy"),
            (b"FUSE mount failed err=no such file or directory", "fuse_missing"),
            (b"FUSE mount failed err=no such device", "fuse_missing"),
            (b"FUSE mount failed err=invalid argument", "fuse_invalid"),
            (b"permission denied\nFUSE mount failed\ninvalid argument", "fuse_mount"),
            (
                b"fusermount3: mount failed: Operation not permitted\nFUSE mount failed err=fusermount exited with code 256",
                "fuse_permission",
            ),
            (
                b"fusermount: mount failed: Device or resource busy\nFUSE mount failed",
                "fuse_busy",
            ),
            (
                b"/usr/bin/fusermount3: failed to open /dev/fuse: Permission denied\nFUSE mount failed",
                "fuse_permission",
            ),
            (
                b"/bin/fusermount: failed to access mountpoint /test: No such file or directory\nFUSE mount failed",
                "fuse_missing",
            ),
            (
                b"fusermount3: mount failed: Operation not permitted\nFUSE mount failed err=invalid argument",
                "fuse_invalid",
            ),
            (b"fusermount3: mount failed: Permission denied", "unexpected"),
            (
                b"other: fusermount3: mount failed: Permission denied\nFUSE mount failed",
                "fuse_mount",
            ),
            (
                b"fusermount: unrelated: Permission denied\nFUSE mount failed",
                "fuse_mount",
            ),
            (b"unrelated failure: permission denied", "unexpected"),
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

    def test_mount_error_and_helper_can_be_on_separate_streams(self):
        logs = subprocess.CompletedProcess(
            [],
            0,
            stdout=b"FUSE mount failed err=exit status 1\n",
            stderr=b"fusermount3: mount failed: Invalid argument\n",
        )
        with patch.object(run, "command", return_value=logs):
            self.assertEqual(run.core_exit_reason("synthetic"), "fuse_invalid")

    def test_core_bridge_and_importer_share_the_default_mount(self):
        mount = "/mnt/flodni-virtual"
        target = f"{mount}/movies/example.mkv".encode()
        with (
            patch.object(self.stack, "start") as start,
            patch.object(self.stack, "execute") as execute,
            patch.object(run, "wait_for"),
            patch.object(
                self.stack, "call", return_value={"body": "Ok.", "cookie": "test"}
            ),
        ):
            self.stack.start_core()
            self.assertIn(f"FLODNI_MOUNT_PATH={mount}", start.call_args.args[2])
            self.assertEqual(execute.call_args.args[-1], mount)
            self.stack.bridge_state = "test"
            self.stack.start_bridge("synthetic")
            self.assertIn(f"CLOUD_ROOT={mount}", start.call_args.args[2])
            for category in (run.MOVIE, run.NZB_CATEGORY):
                execute.reset_mock()
                execute.side_effect = [target, b"[MoveStatus] MoveComplete", target]
                self.stack.import_media(
                    f"{run.STAGE}/{category}/job/file.mkv", "/library/file.mkv"
                )
                self.assertIn(f"CLOUD_ROOT={mount}", execute.call_args_list[1].args)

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
