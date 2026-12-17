"""Deterministic tests for concurrent torrent jobs and staging ownership."""

import json
import os
import stat
import threading
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest


class TorrentJobChecks(LocalBridgeTest):
    category = "radarr-cloud"
    first = "a" * 40
    second = "b" * 40

    def setUp(self):
        super().setUp()
        self.bridge.LINK_ROOT.mkdir()
        self.stage = self.bridge.LINK_ROOT / self.category
        self.stage.mkdir()
        self.journal = self.root / "torrents.json"
        self.store = self.bridge.Store(self.journal)
        self.handler = SimpleNamespace(store=self.store, reply=lambda body: body)
        metadata = patch.object(
            self.bridge, "library_request", return_value={"type": "movie"}
        )
        metadata.start()
        self.addCleanup(metadata.stop)

    def add(self, info_hash, name="Synthetic"):
        magnet = f"magnet:?xt=urn:btih:{info_hash}&dn={name}"
        return self.bridge.Bridge.add(
            self.handler, {"category": self.category, "urls": magnet}, []
        )

    def delete(self, info_hash):
        return self.bridge.Bridge.api(
            self.handler,
            "torrents/delete",
            {"hashes": info_hash, "deleteFiles": "true"},
            [],
        )

    @staticmethod
    def answer(name):
        return {"files": [{"fuse_path": f"movies/{name}/Sample.mkv", "size": 1}]}

    def folder(self, info_hash):
        return Path(self.store.get(info_hash)["content_path"])

    def synchronous_add(self, info_hash, fit="first", name="Synthetic"):
        def thread(*, target, args, daemon):
            return SimpleNamespace(start=lambda: target(*args))

        with (
            patch.object(self.bridge.threading, "Thread", side_effect=thread),
            patch.object(self.bridge, "request", return_value=self.answer(fit)),
        ):
            self.assertEqual(self.add(info_hash, name), "Ok.")

    def test_colliding_jobs_each_own_an_exclusive_folder(self):
        legacy = self.stage / "Synthetic"
        legacy.mkdir()
        marker = legacy / "Sample.mkv"
        marker.symlink_to("/outside/Keep.mkv")
        self.synchronous_add(self.first)
        first = self.folder(self.first)
        self.synchronous_add(self.second, fit="second")
        second = self.folder(self.second)
        self.assertNotEqual(first, second)
        self.assertNotIn(legacy, [first, second])
        self.assertEqual(
            os.readlink(first / "Sample.mkv"), "/cloud/virtual/movies/first/Sample.mkv"
        )
        self.assertEqual(
            os.readlink(second / "Sample.mkv"),
            "/cloud/virtual/movies/second/Sample.mkv",
        )
        self.assertEqual(os.readlink(marker), "/outside/Keep.mkv")
        other = first / "Unowned.mkv"
        other.symlink_to("/cloud/virtual/movies/other/Unowned.mkv")
        self.delete(self.first)
        self.assertFalse((first / "Sample.mkv").is_symlink())
        self.assertTrue(other.is_symlink())
        self.assertTrue((second / "Sample.mkv").is_symlink())

    def test_delete_leaves_staging_shared_by_legacy_rows(self):
        folder = self.stage / "Synthetic"
        folder.mkdir()
        link = folder / "Sample.mkv"
        link.symlink_to("/cloud/virtual/movies/first/Sample.mkv")
        rows = {
            h: {
                "hash": h,
                "category": self.category,
                "name": "Synthetic",
                "state": "stoppedUP",
                "content_path": str(folder),
                "files": [{"name": "Sample.mkv", "size": 1}],
            }
            for h in (self.first, self.second)
        }
        self.journal.write_text(json.dumps(rows))
        self.store = self.handler.store = self.bridge.Store(self.journal)
        self.delete(self.first)
        self.assertTrue(link.is_symlink())
        self.assertEqual(self.store.get(self.second), rows[self.second])
        self.delete(self.second)
        self.assertFalse(folder.exists())

    def test_one_worker_claimed_for_a_duplicate_add(self):
        barrier = threading.Barrier(2)
        claim = self.store.claim
        worker_args = []
        replies = []

        def launch(*args, **kwargs):
            worker_args.append(kwargs["args"])
            return SimpleNamespace(start=lambda: None)

        def claim_concurrently(*args):
            barrier.wait(timeout=5)
            return claim(*args)

        calls = [
            threading.Thread(target=lambda: replies.append(self.add(self.first)))
            for _ in range(2)
        ]
        with (
            patch.object(self.bridge.threading, "Thread", side_effect=launch),
            patch.object(self.store, "claim", side_effect=claim_concurrently),
        ):
            for call in calls:
                call.start()
            for call in calls:
                call.join(10)
        self.assertEqual(replies, ["Ok.", "Ok."])
        self.assertEqual(len(worker_args), 1)
        self.assertEqual(self.store.get(self.first)["state"], "metaDL")

    def test_deleted_worker_cannot_stage_or_complete_replacement(self):
        workers = []
        started = threading.Event()
        release = threading.Event()

        def mock_request(*_args, **_kwargs):
            started.set()
            if not release.wait(5):
                raise TimeoutError
            return self.answer("old")

        def launch(*, target, args, daemon):
            workers.append((target, args))
            return SimpleNamespace(start=lambda: None)

        with patch.object(self.bridge.threading, "Thread", side_effect=launch):
            self.assertEqual(self.add(self.first, name="Old"), "Ok.")

        with patch.object(self.bridge, "request", side_effect=mock_request):
            target, args = workers.pop()
            worker = threading.Thread(target=target, args=args)
            worker.start()
            try:
                self.assertTrue(started.wait(5))
                self.delete(self.first)
                with patch.object(self.bridge.threading, "Thread", side_effect=launch):
                    self.assertEqual(self.add(self.first, name="New"), "Ok.")
            finally:
                release.set()
                worker.join(5)
        self.assertFalse(worker.is_alive())
        self.assertEqual(list(self.stage.iterdir()), [])
        self.assertEqual(self.store.get(self.first)["name"], "New")
        self.assertEqual(self.store.get(self.first)["state"], "metaDL")
        with patch.object(self.bridge, "request", return_value=self.answer("new")):
            target, args = workers.pop()
            target(*args)
        self.assertEqual(
            os.readlink(self.folder(self.first) / "Sample.mkv"),
            "/cloud/virtual/movies/new/Sample.mkv",
        )

    def test_failed_add_and_removal_leave_effective_and_durable_state(self):
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.add(self.first)
        self.assertIsNone(self.store.get(self.first))
        self.assertEqual(json.loads(self.journal.read_text()), {})
        self.synchronous_add(self.first)
        row = self.store.get(self.first)
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.delete(self.first)
        self.assertEqual(self.store.get(self.first), row)
        self.assertEqual(json.loads(self.journal.read_text())[self.first], row)
        self.assertTrue((self.folder(self.first) / "Sample.mkv").is_symlink())

    def test_journal_replacement_uses_private_unique_temporary_file(self):
        original = self.root / "unrelated.json"
        original.write_text("untouched")
        stale = self.journal.with_suffix(".tmp")
        stale.symlink_to(original)
        self.synchronous_add(self.first)
        self.assertTrue(stale.is_symlink())
        self.assertEqual(original.read_text(), "untouched")
        self.assertFalse(self.journal.is_symlink())
        self.assertEqual(stat.S_IMODE(self.journal.stat().st_mode), 0o600)
        self.assertEqual(
            set(self.root.iterdir()), {original, self.journal, stale, self.stage.parent}
        )

    def test_failed_completion_write_rolls_back_staging(self):
        save = self.store.save

        def fail_complete():
            if self.store.torrents[self.first]["state"] == "stoppedUP":
                raise OSError
            save()

        with patch.object(self.store, "save", side_effect=fail_complete):
            self.synchronous_add(self.first)
        self.assertEqual(list(self.stage.iterdir()), [])
        self.assertEqual(self.store.get(self.first)["state"], "error")
        self.assertNotIn("content_path", self.store.get(self.first))

    def test_job_can_be_claimed_again_after_both_completion_writes_fail(self):
        save = self.store.save

        def fail_final_writes():
            if self.store.torrents[self.first]["state"] != "metaDL":
                raise OSError
            save()

        with patch.object(self.store, "save", side_effect=fail_final_writes):
            self.synchronous_add(self.first)
        self.assertEqual(list(self.stage.iterdir()), [])
        self.assertEqual(self.store.get(self.first)["state"], "error")
        self.assertEqual(
            json.loads(self.journal.read_text())[self.first]["state"], "metaDL"
        )
        self.synchronous_add(self.first, fit="retry")
        self.assertEqual(self.store.get(self.first)["state"], "stoppedUP")
