"""Synthetic Core startup and staged torrent checks without Docker."""

import contextlib
import io
import json
import subprocess
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import call, patch

from bridge.e2e import run


class StagedTorrentChecks(unittest.TestCase):
    key = "12345678" + "0" * 24 + "abcdef01"
    release = "Flodni.E2E.2026.1080p.WEB-DL"
    folder = f"{run.STAGE}/{run.MOVIE}/{release}." + "a" * 32
    name = "Flodni_E2E_2026_1080p_abcdef01.mkv"
    source = f"{folder}/{name}"
    target = f"{run.MOUNT}/movies/{name}\n".encode()
    marker = f"[GoProxy] 2026/01/01 00:00:00 === RELEASE VIRTUAL === path=/mnt/flodni-real/movies/{name}\n".encode()
    header = b"x" * 4096

    def setUp(self):
        self.stack = run.Stack(SimpleNamespace(seeder="synthetic"), Path("."))
        self.job = {
            "hash": self.key,
            "category": run.MOVIE,
            "name": self.release,
            "content_path": self.folder,
            "size": 32768,
            "total_size": 32768,
            "state": "stoppedUP",
            "progress": 1,
        }
        self.file = {"index": 0, "name": self.name, "size": 32768, "progress": 1}
        self.qb = self.enterContext(
            patch.object(self.stack, "qb", return_value=json.dumps([self.file]))
        )
        self.execute = self.enterContext(patch.object(self.stack, "execute"))
        self.execute.side_effect = [
            self.target,
            b"32768\n",
            self.header,
            self.header,
            self.header,
            b"1\n",
        ]
        self.enterContext(
            patch.object(
                self.stack, "torrent_reference", return_value=("/reference", 32768)
            )
        )
        self.logs = self.enterContext(
            patch.object(run, "docker", side_effect=[b"", self.marker, self.marker * 2])
        )

    def test_seeder_hash_must_match_captured_hash_in_full(self):
        with (
            patch.object(self.stack, "start"),
            patch.object(self.stack, "volume"),
            patch.object(run, "wait_for"),
        ):
            self.execute.side_effect = [self.key.encode(), self.key.encode()]
            self.assertEqual(self.stack.seed_torrent(), self.key)
            self.execute.assert_any_call("seeder", "cat", "/e2e/hash")
            for other in (b"f" * 32 + b"abcdef01", b"private"):
                self.execute.side_effect = [self.key.encode(), other]
                with self.assertRaises(RuntimeError):
                    self.stack.seed_torrent()

    def test_two_header_opens_before_import_match_seeder_and_release(self):
        output = io.StringIO()
        self.logs.side_effect = [b"", b"private-canary", self.marker, self.marker * 2]
        with contextlib.redirect_stdout(output), patch.object(run.time, "sleep"):
            self.assertEqual(
                self.stack.observe_staged_torrent(self.job, self.key), self.source
            )
        self.assertEqual(
            output.getvalue(),
            "PASS staged torrent header, reopen and FUSE handle releases\n",
        )
        self.qb.assert_called_once_with("files", query={"hash": self.key})
        mounted = call(
            "flodni",
            "timeout",
            "40",
            "dd",
            f"if={self.source}",
            "bs=4096",
            "skip=0",
            "count=1",
            "status=none",
            timeout=50,
        )
        self.assertEqual(self.execute.call_args_list[3:5], [mounted, mounted])
        self.assertEqual(
            self.execute.call_args_list[2],
            call(
                "seeder",
                "timeout",
                "40",
                "dd",
                "if=/reference",
                "bs=4096",
                "skip=0",
                "count=1",
                "status=none",
                timeout=50,
            ),
        )
        self.assertEqual(
            self.execute.call_args_list[-1],
            call("fixtures", "cat", "/tmp/fixture-canary"),
        )

    def test_enforcement_requires_bridge_and_core_evidence_before_direct_check(self):
        verified = b"2026-01-01 00:00:00 Torrent readiness verified\n"
        posted = b'[GoProxy] 2026/01/01 00:00:00 [Control] token "bridge-e2e" POST "/api/library/readiness"\n'
        endpoint = "/api/library/readiness"
        target = {
            "hash": self.key,
            "size": 32768,
            "file_index": 1,
            "fuse_path": f"movies/{self.name}",
        }
        with patch.object(self.stack, "call") as request:
            for logs in ([b"private", posted], [verified, b"private"]):
                self.logs.side_effect = logs
                with self.assertRaisesRegex(
                    RuntimeError, "^Missing .*readiness evidence$"
                ):
                    self.stack.verify_torrent_readiness(self.key, 32768)
            request.assert_not_called()
            self.logs.side_effect = [verified, posted]
            request.side_effect = [
                {"body": json.dumps({"outcome": outcome})}
                for outcome in ("sampled", "mismatch", "mismatch")
            ]
            self.stack.verify_torrent_readiness(self.key, 32768)
            self.assertEqual(
                request.call_args_list,
                [
                    call(endpoint, method="POST", target=target),
                    call(
                        endpoint,
                        method="POST",
                        target=target | {"hash": "0" + self.key[1:]},
                    ),
                    call(endpoint, method="POST", target=target | {"file_index": 2}),
                ],
            )

    def test_enforcement_refuses_ambiguous_or_false_samples(self):
        for outcomes in (
            ("timeout",),
            ("unavailable",),
            ("sampled", "sampled"),
            ("sampled", "mismatch", "sampled"),
        ):
            self.logs.side_effect = [
                b"2026-01-01 00:00:00 Torrent readiness verified\n",
                b'[GoProxy] 2026/01/01 00:00:00 [Control] token "bridge-e2e" POST "/api/library/readiness"\n',
            ]
            with (
                self.subTest(outcomes=outcomes),
                patch.object(
                    self.stack,
                    "call",
                    side_effect=[
                        {"body": json.dumps({"outcome": outcome})}
                        for outcome in outcomes
                    ],
                ),
                self.assertRaises(RuntimeError),
            ):
                self.stack.verify_torrent_readiness(self.key, 32768)

    def test_enforcement_never_exposes_unfinished_torrent(self):
        self.stack.args.enforce = True
        self.job["message"] = ""
        pending = {
            "message": "",
            "hash": self.key,
            "state": "metaDL",
            "progress": 0,
            "save_path": "",
            "content_path": "",
            "completion_on": -1,
        }
        self.qb.return_value = "Ok."
        for change in (
            {"progress": 0.5},
            {"state": "stoppedUP"},
            {"save_path": self.folder},
            {"content_path": self.source},
            {"completion_on": 1},
            {"hash": "1" * 40},
        ):
            with (
                self.subTest(change=change),
                patch.object(
                    self.stack,
                    "torrent_info",
                    side_effect=[[pending | change], [self.job]],
                ),
                patch.object(run.time, "sleep"),
                self.assertRaises(RuntimeError),
            ):
                self.stack.submit_torrent(self.key)
        with (
            patch.object(
                self.stack, "torrent_info", side_effect=[[pending], [self.job]]
            ),
            patch.object(run.time, "sleep"),
        ):
            self.assertEqual(self.stack.submit_torrent(self.key), self.job)

    def test_enforcement_cannot_run_against_previous_version(self):
        with (
            patch("sys.argv", ["run.py", "--enforce", "--previous-bridge", "old"]),
            contextlib.redirect_stderr(io.StringIO()) as errors,
            self.assertRaises(SystemExit),
        ):
            run.main()
        self.assertIn("not allowed with argument", errors.getvalue())
        self.logs.assert_not_called()

    def test_wrong_job_or_file_never_touches_staging(self):
        for update in (
            {"hash": "f" * 32 + self.key[-8:]},
            {"content_path": self.folder + "/.."},
            {"category": "sonarr-cloud"},
            {"size": 1},
        ):
            with self.subTest(update=update), self.assertRaises(RuntimeError):
                self.stack.observe_staged_torrent(self.job | update, self.key)
        for update in ({"size": 1}, {"name": "../file.mkv"}, {"index": 1}):
            self.qb.return_value = json.dumps([self.file | update])
            with self.subTest(update=update), self.assertRaises(RuntimeError):
                self.stack.observe_staged_torrent(self.job, self.key)
        self.execute.assert_not_called()

    def test_wrong_link_inside_mount_never_followed(self):
        for original, wrong in (
            (b"movies/", b"tv/"),
            (b"2026", b"2025"),
            (b"1080p", b"2160p"),
            (b"abcdef01", b"12345678"),
        ):
            self.execute.reset_mock()
            self.execute.side_effect = [self.target.replace(original, wrong)]
            with self.subTest(original=original), self.assertRaises(RuntimeError):
                self.stack.observe_staged_torrent(self.job, self.key)
            self.execute.assert_called_once_with("flodni", "readlink", self.source)

    def test_mounted_size_first_header_and_reopen_must_all_match(self):
        for results in (
            [b"8"],
            [b"32768", self.header, b""],
            [b"32768", self.header, b"y" * 4096],
            [b"32768", self.header, self.header, b"x" * 4095],
        ):
            self.execute.side_effect = [self.target, *results]
            self.logs.side_effect = [b"", self.marker, self.marker * 2]
            with self.assertRaises(RuntimeError):
                self.stack.observe_staged_torrent(self.job, self.key)

    def test_stale_release_or_unrelated_log_cannot_confirm_new_handle(self):
        self.logs.side_effect = [self.marker]
        with self.assertRaises(RuntimeError):
            self.stack.observe_staged_torrent(self.job, self.key)
        self.logs.side_effect = [
            b"",
            b"private-canary\n" + self.marker.replace(b"abcdef01", b"12345678"),
        ]
        self.execute.side_effect = [self.target, b"32768", self.header, self.header]
        with (
            patch.object(run.time, "monotonic", side_effect=[0, 0, 100]),
            patch.object(run.time, "sleep"),
            self.assertRaisesRegex(
                RuntimeError, "^Timed out waiting for torrent handle release$"
            ),
        ):
            self.stack.observe_staged_torrent(self.job, self.key)

    def test_log_timeout_never_exposes_docker_output(self):
        self.logs.side_effect = subprocess.TimeoutExpired(
            "private", 5, output=b"private"
        )
        with self.assertRaisesRegex(
            RuntimeError, "^Torrent release evidence unavailable$"
        ):
            self.stack.observe_staged_torrent(self.job, self.key)


class CoreReadinessChecks(unittest.TestCase):
    def setUp(self):
        self.stack = run.Stack(
            SimpleNamespace(core="synthetic", enforce=False), Path(".")
        )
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
