"""Simulate the isolated restore rehearsal without Docker or actual disk pressure."""

import contextlib
import errno
import io
import json
import os
import sqlite3
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, call, mock_open, patch

from bridge.e2e import restore


class CopyTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.old = Path(work.name) / "old"
        self.new = Path(work.name) / "new"
        for root in (self.old, self.new):
            for name in restore.STORES:
                (root / name).mkdir(parents=True)
        self.db = self.old / "core_state/STATE/tiramisu.db"
        (self.db.parent / "usenet").mkdir(parents=True)
        (self.db.parent / "usenet/sample.json").write_text("{}")
        (self.old / "core_state/config.db").write_bytes(b"sample")
        with contextlib.closing(sqlite3.connect(self.db)) as db:
            db.execute("CREATE TABLE metadata_failures(hash TEXT, last_swarm_read INT)")
            db.execute("INSERT INTO metadata_failures VALUES ('fixture', 1)")
            db.commit()
        (self.old / "bridge_state/torrents.json").write_text('{"fixture": {}}')
        (self.old / "bridge_state/usenet.json").write_text('{"job": {}}')
        (self.old / "stage/link").symlink_to("/absent-in-copy-helper")
        (self.old / "core_source/stub").write_bytes(b"stub")

    def test_exact_cold_copy_preserves_dangling_links(self):
        restore.copy_stores(self.old, self.new)
        self.assertEqual(
            (self.new / "stage/link").readlink(), Path("/absent-in-copy-helper")
        )
        self.assertEqual((self.new / "core_source/stub").read_bytes(), b"stub")
        with self.assertRaises(RuntimeError):
            restore.copy_stores(self.old, self.new)

    def test_missing_engine_or_application_record_rejected(self):
        (self.old / "core_state/config.db").write_bytes(b"")
        with self.assertRaises(RuntimeError):
            restore.copy_stores(self.old, self.new)

    def test_wrong_application_identity_rejected(self):
        (self.old / "bridge_state/torrents.json").write_text('{"other": {}}')
        with self.assertRaises(RuntimeError):
            restore.copy_stores(self.old, self.new)


class PressureTests(unittest.TestCase):
    def exercise(self, filesystem="tmpfs", size=256, error=errno.ENOSPC):
        mount = f"1 0 0:1 / /pressure rw - {filesystem} tmpfs rw\n"
        with (
            patch("builtins.open", mock_open(read_data=mount)),
            patch.dict(os.environ, STATE_DIR="/pressure"),
            patch("os.geteuid", return_value=65534),
            patch(
                "os.statvfs",
                return_value=SimpleNamespace(f_blocks=size, f_frsize=4096, f_bavail=0),
            ),
            patch("os.open", return_value=99) as opened,
            patch("os.write", side_effect=[4096, OSError(error, "synthetic")]) as write,
            patch("os.close"),
        ):
            self.opened = opened
            restore.fill_tmpfs()
            self.assertEqual(write.call_count, 2)
            self.assertLessEqual(len(write.call_args_list[0].args[1]), 1048577)

    def test_full_only_on_bounded_private_tmpfs(self):
        self.exercise()
        self.opened.assert_called_once()
        for fs, size in (("overlay", 256), ("tmpfs", 257), ("tmpfs", 0)):
            with self.assertRaises(RuntimeError):
                self.exercise(fs, size)
            self.opened.assert_not_called()
        with self.assertRaises(OSError):
            self.exercise(error=errno.EIO)


class RehearsalTests(unittest.TestCase):
    def setUp(self):
        args = SimpleNamespace(
            core="core", bridge="bridge", seeder="seeder", enforce=False
        )
        self.stack = restore.Rehearsal(args, Path("synthetic"))
        for name in restore.STORES:
            setattr(self.stack, name, "old-" + name)

    def test_token_and_ownership_helpers_use_rehearsal_logging_policy(self):
        def fake_openssl(*args):
            Path(args[-1]).touch()

        for kind in (restore.Rehearsal, restore.run.Stack):
            with (
                self.subTest(kind=kind),
                tempfile.TemporaryDirectory() as work,
                patch.object(restore.run, "command", side_effect=fake_openssl),
                patch.object(
                    restore.run, "docker", return_value=b"synthetic\n{}\n"
                ) as docker,
            ):
                stack = kind(self.stack.args, Path(work))
                stack.volume = Mock(return_value="test")
                stack.prepare()
                helpers = [c.args for c in docker.call_args_list if c.args[0] == "run"]
                self.assertEqual(len(helpers), 2)
                self.assertIn("new-token", helpers[0])
                for args, image in zip(helpers, ("core", "bridge")):
                    flags = args[: args.index(image)]
                    self.assertEqual(
                        "--log-driver=none" in flags, kind is restore.Rehearsal
                    )
                    if kind is restore.Rehearsal:
                        self.assertIn(stack.labels[1], flags)

    def test_cold_transition_stops_both_and_switches_every_volume(self):
        events = Mock()
        self.stack.remove = events.remove
        self.stack.volume = Mock(side_effect=lambda name: "new-" + name)
        with patch.object(restore.run, "docker", events.docker):
            self.stack.replace_stores()
        self.assertEqual(
            events.mock_calls[:2], [call.remove("bridge"), call.remove("flodni")]
        )
        copy = events.docker.call_args.args
        self.assertIn("none", copy)
        self.assertIn("--log-driver=none", copy[: copy.index("bridge")])
        for name in restore.STORES:
            self.assertIn(f"old-{name}:/cold/{name}:ro", copy)
            self.assertIn(f"new-{name}:/restored/{name}", copy)
            self.assertEqual(getattr(self.stack, name), "new-" + name)

    def test_copy_failure_never_switches_a_subset(self):
        self.stack.remove = Mock()
        self.stack.volume = Mock(side_effect=lambda name: "new-" + name)
        with (
            patch.object(restore.run, "docker", side_effect=RuntimeError),
            self.assertRaises(RuntimeError),
        ):
            self.stack.replace_stores()
        for name in restore.STORES:
            self.assertEqual(getattr(self.stack, name), "old-" + name)

    def test_forced_stop_cannot_qualify_as_a_cold_copy(self):
        for role in ("bridge", "flodni"):
            with (
                patch.object(restore.run, "docker", side_effect=[b"", b"exited 137"]),
                self.assertRaises(RuntimeError),
            ):
                self.stack.remove(role)

    def test_only_restored_volumes_on_new_services(self):
        names = {name: getattr(self.stack, name) for name in restore.STORES}

        def mount(name):
            return {"Type": "volume", "Name": names[name]}

        core = [mount(k) for k in ("core_state", "core_source", "stage", "library")]
        bridge = [mount("bridge_state"), mount("stage")]
        with patch.object(restore.run, "docker") as inspect:
            inspect.return_value = (
                json.dumps(core) + "\n" + json.dumps(bridge)
            ).encode()
            self.stack.check_mounts()
            bridge[1]["Name"] = "previous-stage"
            inspect.return_value = (
                json.dumps(core) + "\n" + json.dumps(bridge)
            ).encode()
            with self.assertRaises(RuntimeError):
                self.stack.check_mounts()

    def test_cleanup_restricts_selection_and_continues_after_failure(self):
        owned = b"f" * 64
        with patch.object(restore.run, "docker") as docker:
            docker.side_effect = [
                owned,
                RuntimeError("timeout"),
                owned,
                b"",
                owned,
                b"",
            ]
            with self.assertRaises(RuntimeError):
                self.stack.cleanup()
            calls = docker.call_args_list
            self.assertEqual(len(calls), 6)
            for query, removal in zip(calls[::2], calls[1::2]):
                self.assertEqual(
                    query.args[-2:], ("--filter", "label=" + self.stack.labels[1])
                )
                self.assertEqual(removal.args[-1], owned.decode())

    def test_disk_mount_only_for_bridge_in_pressure_case(self):
        for case, role in (
            ("disk-full", "bridge"),
            ("restore", "bridge"),
            ("disk-full", "flodni"),
        ):
            self.stack.args.case = case
            with patch.object(restore.run, "docker") as docker:
                self.stack.start(role, role, [])
                args = docker.call_args_list[0].args
                self.assertIn(self.stack.labels[1], args)
                self.assertIn("--log-driver=none", args)
                self.assertIn("--dns=127.0.0.1", args)
                self.assertNotIn("-p", args)
                pressure = case == "disk-full" and role == "bridge"
                self.assertEqual("--tmpfs" in args, pressure)
                self.assertEqual("STATE_DIR=/pressure" in args, pressure)

    def test_restore_refuses_duplicates_and_wrong_bytes(self):
        job = {"hash": "fixture", "size": 32768}
        news = {"nzo_id": "job"}
        stack = self.stack
        stack.execute = Mock()
        stack.seed_torrent = Mock(return_value="fixture")
        stack.submit_torrent = Mock(return_value=job)
        stack.submit_nzb = Mock(return_value=news)
        stack.torrent_reference = Mock(return_value=("fixture", 32768))
        stack.torrent_source = Mock(return_value="stage")
        stack.assert_canary_silent = Mock()
        stack.nzb_source = Mock(return_value="news")
        stack.compare_torrent = Mock()
        stack.compare_nzb = Mock()
        stack.install_importer = Mock()
        stack.import_media = Mock(return_value=b"mounted")
        stack.replace_stores = Mock()
        stack.check_mounts = Mock()
        stack.start_core = Mock()
        stack.start_bridge = Mock()
        stack.sab = Mock(
            side_effect=lambda mode: {
                mode: {"slots": [news] if mode == "history" else []}
            }
        )
        stack.qb = Mock(return_value=json.dumps([job]))
        stack.read_blocks = Mock(return_value=b"z" * 4096)
        stack.execute.return_value = b"mounted"
        self.assertGreaterEqual(stack.restore(), 0)
        stack.submit_torrent.assert_called_once()
        stack.submit_nzb.assert_called_once()
        stack.replace_stores.assert_called_once()
        stack.qb.return_value = json.dumps([job, job])
        with self.assertRaises(RuntimeError):
            stack.restore()
        stack.qb.return_value = json.dumps([job])
        stack.read_blocks.side_effect = [b"a" * 4096, b"b" * 4096]
        with self.assertRaises(RuntimeError):
            stack.restore()

    def test_disk_full_requires_exact_refusal_and_unchanged_commit(self):
        stack = self.stack
        first, second = {"nzo_id": "a"}, {"nzo_id": "b"}
        original = b'{"a": {}}'
        retried = b'{"a": {}, "b": {}}'
        for status, after, final, ok in (
            (500, original, retried, True),
            (503, original, retried, False),
            (500, b"{}", retried, False),
            (500, original, b'{"a":{"changed":1},"b":{}}', False),
        ):
            with self.subTest(status=status, after=after):
                stack.submit_nzb = Mock(side_effect=[first, second])
                stack.check_news = Mock()
                stack.compare_nzb = Mock()
                stack.nzb_source = Mock()
                reply = {
                    "status": status,
                    "body": '{"status":false,"error":"bridge failure"}',
                }
                stack.execute = Mock(
                    side_effect=[
                        original,
                        b"",
                        json.dumps(reply).encode(),
                        after,
                        b"",
                        final,
                        b"",
                    ]
                )
                if ok:
                    stack.disk_full()
                    self.assertEqual(stack.submit_nzb.call_count, 2)
                else:
                    with self.assertRaises(RuntimeError):
                        stack.disk_full()
                    if final == retried:
                        stack.submit_nzb.assert_called_once()

    def test_failure_is_redacted_and_cleanup_runs(self):
        for failure in ("prepare", "restore", "cleanup"):
            with (
                self.subTest(failure=failure),
                patch.object(restore, "Rehearsal") as stack,
                contextlib.redirect_stderr(io.StringIO()) as err,
                contextlib.redirect_stdout(io.StringIO()) as out,
            ):
                stack.return_value.restore.return_value = 1
                getattr(stack.return_value, failure).side_effect = RuntimeError(
                    "private-fixture"
                )
                self.assertEqual(restore.main(["--case", "restore"]), 1)
                stack.return_value.cleanup.assert_called_once()
                self.assertNotIn("private-fixture", err.getvalue())
                self.assertNotIn("PASS", out.getvalue())
                if failure == "cleanup":
                    self.assertEqual(err.getvalue(), "FAIL restore cleanup\n")
