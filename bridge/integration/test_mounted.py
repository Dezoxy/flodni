"""Offline regression checks for the opt-in mounted client test."""

import contextlib
import hashlib
import io
import os
import signal
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch
from xml.etree import ElementTree as XML

from bridge.e2e import fixtures
from bridge.integration import mounted as m
from bridge.integration import mounted_source as source


class Mounted(unittest.TestCase):
    def setUp(self):
        self.temp = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.docker = self.enterContext(patch.object(m.run, "docker"))
        self.app = Mock(container="client")
        self.app.name = "sonarr"

    def test_require_core_mount_and_health(self):
        correct = "flodni /cloud/virtual fuse.rawBridge rw 0 0"
        self.assertTrue(m.mounted(correct))
        for line in (
            "",
            "flodni /cloud/virtual ext4 rw 0 0",
            "other /cloud/virtual fuse rw 0 0",
            "flodni /cloud/virtual2 fuse rw 0 0",
            correct + "\n" + correct,
        ):
            self.assertFalse(m.mounted(line))
        self.docker.return_value.returncode = 0
        self.docker.return_value.stdout = ""
        with self.assertRaisesRegex(RuntimeError, "missing"):
            m.core_ready(self.app)
        self.docker.return_value.returncode = 2
        self.assertFalse(m.core_ready(self.app))
        self.docker.return_value.returncode = 1
        with self.assertRaisesRegex(RuntimeError, "exited"):
            m.core_ready(self.app)

    def test_require_exact_library_link_and_bytes_as_client(self):
        path = self.temp / "episode.mkv"
        path.symlink_to("/cloud/virtual/usenet/file/episode.mkv")
        digest = hashlib.sha256(b"data").hexdigest()
        self.docker.return_value.stdout = digest + "  -"
        self.docker.return_value.returncode = 0
        m.read_link(self.app, self.temp, "nzb", digest)
        args = self.docker.call_args.args
        self.assertIn(f"{m.run.ARR_UID}:{m.run.ARR_GID}", args)
        self.assertIn("/library/episode.mkv", args)
        self.assertIn(str(path.readlink()), args)
        self.docker.return_value.returncode = 1
        with self.assertRaisesRegex(RuntimeError, "bytes"):
            m.read_link(self.app, self.temp, "nzb", digest)
        self.docker.return_value.returncode = 0
        for value in ("0" * 64, ""):
            self.docker.return_value.stdout = value
            with self.assertRaisesRegex(RuntimeError, "bytes"):
                m.read_link(self.app, self.temp, "nzb", digest)
        self.docker.return_value.stdout = digest
        with self.assertRaises(RuntimeError):
            m.read_link(self.app, self.temp, "torrent", digest)
        path.unlink()
        for bad in ("/cloud/virtual/usenet/../../../other", "/library/episode.mkv"):
            path.symlink_to(bad)
            with self.assertRaises(RuntimeError):
                m.read_link(self.app, self.temp, "nzb", digest)
            path.unlink()
        path.write_bytes(b"data")
        with self.assertRaises(RuntimeError):
            m.read_link(self.app, self.temp, "nzb", digest)

    def test_history_and_bridge_must_agree_on_exactly_one_job(self):
        grab = {"eventType": "grabbed", "episodeId": 1, "downloadId": "a", "id": 1}
        result = dict(grab, eventType="downloadFolderImported", id=2)
        identity = m.history(self.app, [grab, result])
        self.assertNotEqual(
            identity,
            m.history(
                self.app, [dict(grab, downloadId="b"), dict(result, downloadId="b")]
            ),
        )
        for rows in (
            [grab],
            [result],
            [grab, result, result],
            [grab, dict(result, episodeId=2)],
            [grab, dict(result, downloadId="b")],
            [grab, dict(result, id=1)],
        ):
            with self.assertRaises(RuntimeError):
                m.history(self.app, rows)
        category = "sonarr-usenet"
        row = {
            "posts": 1,
            "items": 1,
            "jobs": 1,
            "staged": 1,
            "client_imported_jobs": 1,
            "client_grabbed_rows": 1,
            "client_imported_rows": 1,
        }
        snapshot = {"status": "ok", "days": {"first": {category: row}}}
        m.counts(snapshot, category)
        for field in (
            "posts",
            "items",
            "jobs",
            "staged",
            "client_imported_jobs",
            "retries",
        ):
            with self.assertRaises(RuntimeError):
                m.counts(
                    {
                        "status": "ok",
                        "days": {
                            "first": {category: row},
                            "next": {category: {field: 1}},
                        },
                    },
                    category,
                )
        with self.assertRaises(RuntimeError):
            m.counts(snapshot, "radarr-usenet")

    def test_failed_start_cleans_only_owned_resources(self):
        resources = m.Resources()
        self.docker.return_value.stdout = "a" * 64

        def docker(*args, **kwargs):
            if args[0] == "start":
                raise RuntimeError("startup failure")
            return Mock(stdout="a" * 64 if args[0] == "create" else "", returncode=0)

        self.docker.side_effect = docker
        with self.assertRaisesRegex(RuntimeError, "startup failure"), resources:
            resources.start("fixture", "sha256:" + "b" * 64)
        calls = [call.args for call in self.docker.call_args_list]
        self.assertIn("--pull=never", calls[0])
        self.assertIn(resources.label, calls[0])
        self.assertTrue(any(c[0] == "rm" and "a" * 64 in c for c in calls))
        self.assertFalse(any("--privileged" in c or "-p" in c for c in calls))

    def test_sigterm_during_start_removes_exact_owned_stack(self):
        self.check_cancellation(cancel_at_start=True)

    def test_sigterm_during_cleanup_finishes_before_exit(self):
        self.check_cancellation(cancel_at_start=False)

    def test_sigterm_does_not_hide_remaining_container(self):
        self.check_cancellation(cancel_at_start=False, final_scan="remaining")

    def test_sigterm_does_not_hide_failed_cleanup_check(self):
        self.check_cancellation(cancel_at_start=False, final_scan="failed")

    def check_cancellation(self, *, cancel_at_start, final_scan="clean"):
        # A missing CLI handler must fail the test, not kill the test runner.
        def unexpected(*_):
            self.fail("SIGTERM escaped the mounted CLI")

        previous = signal.signal(signal.SIGTERM, unexpected)
        self.addCleanup(signal.signal, signal.SIGTERM, previous)
        stack = m.Resources()
        first, second, network = ("a" * 64, "b" * 64, "c" * 64)
        ids = iter([first, second])
        networks = iter([network, ""])
        scans = iter(["clean", final_scan])
        removed = []

        def docker(*args, **kwargs):
            if args[0] == "create":
                return Mock(stdout=next(ids))
            if args[:2] == ("network", "inspect"):
                return Mock(stdout="true")
            if args[:2] == ("start", second) and cancel_at_start:
                signal.raise_signal(signal.SIGTERM)
                self.fail("continued after cancellation")
            if args[0] == "ps" or args[:2] == ("network", "ls"):
                self.assertIn("label=" + stack.label, args)
                if args[0] == "ps":
                    scan = next(scans)
                    if scan == "failed":
                        raise RuntimeError("private fixture")
                    return Mock(stdout=first if scan == "remaining" else "")
                return Mock(stdout=next(networks))
            if args[0] == "rm" or args[:2] == ("network", "rm"):
                signal.raise_signal(signal.SIGTERM)
                removed.append(args)
            return Mock(stdout="")

        def prepare(*_):
            with stack:
                stack.network()
                for role in ("client", "bridge"):
                    stack.start(role, "sha256:" + "d" * 64)
            self.fail("started more work after cancellation")

        self.docker.side_effect = docker
        with (
            patch("sys.argv", ["mounted.py", "--run"]),
            patch.object(m, "local_images"),
            patch.object(m, "prepare", side_effect=prepare),
            contextlib.redirect_stdout(io.StringIO()),
            self.assertRaises(SystemExit) as stopped,
        ):
            m.cli()
        expected = {
            "clean": 128 + signal.SIGTERM,
            "remaining": "Fixture cleanup incomplete",
            "failed": "Could not verify fixture cleanup",
        }
        self.assertEqual(stopped.exception.code, expected[final_scan])
        self.assertIs(signal.getsignal(signal.SIGTERM), unexpected)
        self.assertEqual(
            removed,
            [
                ("rm", "-fv", second),
                ("rm", "-fv", first),
                ("network", "rm", network),
            ],
        )

    def test_news_payload_covers_exact_final_short_article(self):
        path = self.temp / "Synthetic.S01E01.mkv"
        path.write_bytes(b"x" * fixtures.ARTICLE_SIZE + b"\x00tail")
        with patch.multiple(
            fixtures, ARTICLE_COUNT=2, article_data=Mock(), yenc=fixtures.yenc
        ):
            source.install_news(fixtures, path)
            root = XML.fromstring(source.manifest(fixtures, path))
            segments = root.findall(".//{*}segment")
            self.assertEqual(len(segments), 2)
            self.assertEqual(segments[-1].get("bytes"), "5")
            self.assertIn(path.name, root.find("{*}file").get("subject"))
            for part in (1, 2):
                wire = fixtures.yenc("original", part)
                self.assertIn(
                    f"size={path.stat().st_size} name={path.name}\r\n".encode(), wire
                )
            self.assertIn(f"end={path.stat().st_size}\r\n".encode(), wire)
            self.assertIn(b"=yend size=5 ", wire)
            self.assertIn(bytes(b + 42 for b in b"\x00tail"), wire)

    def test_refuse_remote_or_mutable_input(self):
        with patch.dict(os.environ, DOCKER_HOST="tcp://fixture.invalid"):
            with self.assertRaisesRegex(RuntimeError, "local Docker"):
                m.local_images(Mock(), self.temp)
            self.docker.assert_not_called()
        with patch.dict(os.environ, DOCKER_HOST="unix:///synthetic.sock"):
            args = Mock(core="one", bridge="two", seeder="three")
            self.docker.return_value.stdout = "tag"
            with self.assertRaisesRegex(RuntimeError, "unavailable"):
                m.local_images(args, self.temp)
            self.docker.return_value.stdout = "sha256:" + "a" * 64
            self.assertEqual(
                set(m.local_images(args, self.temp).values()),
                {self.docker.return_value.stdout},
            )

    def test_check_failures_do_not_skip_cleanup_or_hide_leftovers(self):
        resources = m.Resources()
        resources.created.extend(["a" * 64, "b" * 64])

        def docker(*args, **kwargs):
            if args[0] == "rm" and args[-1] == "b" * 64:
                raise RuntimeError("timeout")
            return Mock(stdout="b" * 64 if args[0] == "ps" else "", returncode=0)

        self.docker.side_effect = docker
        with self.assertRaisesRegex(RuntimeError, "cleanup"), resources:
            pass
        calls = [call.args for call in self.docker.call_args_list]
        self.assertTrue(any(c[0] == "rm" and c[-1] == "a" * 64 for c in calls))
        self.assertTrue(
            any(c[0] == "ps" and "label=" + resources.label in c for c in calls)
        )

    def test_dry_scenarios_grab_once_and_recheck_after_both_restarts(self):
        for app, protocol in (("sonarr", "nzb"), ("radarr", "torrent")):
            with (
                self.subTest(app=app, protocol=protocol),
                contextlib.ExitStack() as stack,
            ):
                output = stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
                resources = stack.enter_context(
                    patch.object(m, "Resources")
                ).return_value.__enter__.return_value
                resources.start.return_value = "fixture"
                resources.name = "test"
                fixture = stack.enter_context(
                    patch.object(m, "fixture_source", return_value="digest")
                )
                start = stack.enter_context(patch.object(m, "start_core"))
                stop = stack.enter_context(patch.object(m, "stop_core"))
                stack.enter_context(patch.object(m, "wait_bridge"))
                stack.enter_context(
                    patch.object(m.run.Harness, "cleaned", return_value=True)
                )
                stack.enter_context(patch.object(m.run.Harness, "verify_history"))
                client = stack.enter_context(
                    patch.object(m, "start_client")
                ).return_value
                client.history.return_value = {"downloadFolderImported"}
                verify = stack.enter_context(
                    patch.object(m, "verify", side_effect=[1, 2])
                )
                self.docker.return_value.stdout = "0"
                with self.assertRaisesRegex(RuntimeError, "changed import"):
                    m.exercise(self.temp, {"bridge": "test"}, app, protocol)
                fixture.assert_called_once()
                client.grab.assert_called_once()
                self.assertEqual(start.call_count, 2)
                stop.assert_called_once()
                self.assertEqual(verify.call_count, 2)
                self.assertEqual(
                    [c.args for c in self.docker.call_args_list],
                    [
                        ("stop", "fixture"),
                        ("inspect", "-f", "{{.State.ExitCode}}", "fixture"),
                        ("start", "fixture"),
                    ],
                )
                self.assertNotIn("verified before", output.getvalue())
                self.docker.reset_mock()
