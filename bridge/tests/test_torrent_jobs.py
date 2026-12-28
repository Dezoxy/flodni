"""Deterministic tests for concurrent torrent jobs and staging ownership."""

import base64
import json
import os
import stat
import threading
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest, synthetic_torrent
from test_client_history import START, page
from test_sonarr_grabs import grab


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
        self.handler = SimpleNamespace(
            store=self.store,
            reply=lambda body, status=200, **kw: (
                body if status == 200 else (status, body)
            ),
        )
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
        started = threading.Event()
        workers = []
        file_torrent = self.bridge.file_torrent

        def run(*args):
            workers.append(threading.current_thread())
            started.set()
            file_torrent(*args)

        with (
            patch.object(self.bridge, "file_torrent", side_effect=run),
            patch.object(self.bridge, "request", return_value=self.answer(fit)),
        ):
            self.assertEqual(self.add(info_hash, name), "Ok.")
            self.assertTrue(started.wait(5))
            workers[0].join(5)
            self.assertFalse(workers[0].is_alive())

    def test_magnet_identity_is_checked_before_claiming_any_job(self):
        valid = f"magnet:?xt=urn:btih:{self.first}"
        v2 = "xt=urn:btmh:1220" + "aB" * 32
        for invalid in (
            f"magnet:?{v2}",
            f"magnet:?{v2}&xt=urn:btih:{self.first}",
            f"magnet:?dn=x&amp;{v2}&xt=urn:btih:{self.first}",
            f"magnet:?dn=x&amp;xt=urn:btih:{self.first}&{v2}&xt=urn:btih:{self.first}",
            valid + f"&dn={v2}",
            valid + "&%78t=urn:btmh:1220" + "a" * 64,
            valid + f"&{v2}a",
            valid + f"&{v2}&xt=urn:btmh:1220" + "b" * 64,
            valid + f"&{v2}&amp;xt=urn:btih:{self.second}",
            f"https://example.invalid/?xt=urn:btih:{self.first}",
            f"magnet://example.invalid/?xt=urn:btih:{self.first}",
            f"magnet:?xt=urn%3Abtih%3A{self.first}",
            f"magnet:?dn=xt=urn:btih:{self.second}&xt=urn:btih:{self.first}",
            valid + f"&xt=urn:btih:{self.second}",
            valid + f"&amp;xt=urn:btih:{self.second}",
            valid + f"&amp;%78t=urn%3Abtih%3A{self.second}",
            valid + f"&xt=urn:btmh:{self.second}",
            valid + "&xt",
            valid + "&xt=urn:btih:%zz",
            valid + "&xt=urn:btih:bad",
            "magnet:?xt=urn:btih:" + "A" * 31 + "=",
            "magnet:?xt=urn:btih:" + "A" * 31 + "0",
        ):
            with (
                self.subTest(invalid=invalid),
                patch.object(self.store, "claim") as claim,
            ):
                with self.assertRaises(ValueError):
                    self.bridge.magnet_identity(invalid)
                fields = {"category": self.category, "urls": valid + "\n" + invalid}
                self.assertEqual(
                    self.bridge.Bridge.add(self.handler, fields, []), "Fails."
                )
                claim.assert_not_called()

    def test_v1_first_hybrids_preserve_supplementary_hash_and_trackers(self):
        encoded = base64.b32encode(bytes.fromhex(self.first)).decode().lower()
        extra = (
            "&xt=urn:btmh:1220"
            + "aB" * 32
            + "&tr=https%3a%2f%2ft.example%2Fann%3Fk%3DA%252Bb%26x%3D2&tr=udp://t.example:80/a"
        )
        for btih in (self.first, encoded):
            with self.subTest(btih=btih), patch.object(self.store, "claim") as claim:
                magnet = f"magnet:?xt=urn:btih:{btih}{extra}"
                fields = {"category": self.category, "urls": magnet}
                self.assertEqual(self.bridge.magnet_identity(magnet), (self.first, ""))
                self.assertEqual(
                    self.bridge.Bridge.add(self.handler, fields, []), "Ok."
                )
                expected = f"magnet:?xt=urn:btih:{self.first}{extra}"
                claim.assert_called_once_with(
                    [(self.first, self.first, None, expected)], self.category, None
                )

    def test_base32_magnet_files_once_and_keeps_tracker_bytes(self):
        encoded = base64.b32encode(bytes.fromhex(self.first)).decode().lower()
        params = "&dn=Synthetic&tr=https%3a%2f%2ft.example%2Fann%3Fk%3DA%252Bb%26x%3D2&tr=udp://t.example:80/a"
        magnet = f"magnet:?xt=urn:btih:{encoded}{params}&amp;xt=urn:btih:{self.first.upper()}"
        self.assertEqual(self.bridge.magnet_identity(magnet), (self.first, "Synthetic"))
        fields = {
            "category": self.category,
            "urls": magnet + f"\nmagnet:?xt=urn:btih:{self.first}",
        }
        with patch.object(threading.Thread, "start"):
            self.assertEqual(self.bridge.Bridge.add(self.handler, fields, []), "Ok.")
        with patch.object(
            self.bridge, "request", return_value=self.answer("movie")
        ) as request:
            self.store.drain()
            self.assertEqual(self.store.get(self.first)["state"], "stoppedUP")
            request.assert_called_once()
            payload = request.call_args.args[1]
            self.assertEqual(payload["hash"], self.first)
            self.assertEqual(
                payload["magnet"],
                f"magnet:?xt=urn:btih:{self.first}{params}&amp;xt=urn:btih:{self.first}",
            )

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
        info = self.bridge.torrent_info(self.store.get(self.first))
        self.assertEqual((info["added_on"], info["completion_on"]), (-1, -1))
        self.delete(self.first)
        self.assertTrue(link.is_symlink())
        self.assertEqual(self.store.get(self.second), rows[self.second])
        self.delete(self.second)
        self.assertFalse(folder.exists())

    def batch(self, hashes):
        urls = "\n".join(f"magnet:?xt=urn:btih:{h}" for h in hashes)
        return self.bridge.Bridge.add(
            self.handler, {"category": self.category, "urls": urls}, []
        )

    def test_bounded_burst_and_atomic_saturation(self):
        hashes = [f"{i:040x}" for i in range(10)]
        started = threading.Event()
        release = threading.Event()
        lock = threading.Lock()
        calls = []
        workers = set()
        active = 0
        peak = 0

        def blocked(_store, job, *_):
            nonlocal active, peak
            with lock:
                active += 1
                peak = max(peak, active)
                calls.append(job["hash"])
                workers.add(threading.current_thread())
                if active == 4:
                    started.set()
            try:
                if not release.wait(10):
                    raise TimeoutError
            finally:
                with lock:
                    active -= 1

        with patch.object(self.bridge, "file_torrent", side_effect=blocked):
            try:
                self.assertEqual(self.batch(hashes[:7] + hashes[:2]), "Ok.")
                self.assertTrue(started.wait(5))
                before = self.journal.read_bytes()
                self.assertEqual(self.batch(hashes[6:9]), (503, "busy"))
                self.assertEqual(self.journal.read_bytes(), before)
                self.assertIsNone(self.store.get(hashes[7]))
                self.assertIsNone(self.store.get(hashes[8]))
                self.assertEqual(self.batch(hashes[:8]), "Ok.")
                self.assertEqual(self.batch(hashes[:8]), "Ok.")
                self.assertEqual(self.add(hashes[8]), (503, "busy"))
                self.assertEqual(len(calls), 4)
                self.assertEqual(len(self.store.all()), 8)
                self.delete(hashes[0])  # Running, still counts toward capacity.
                self.assertEqual(self.add(hashes[8]), (503, "busy"))
                self.delete(hashes[7])  # Queued, releases its place immediately.
                self.assertEqual(self.add(hashes[8]), "Ok.")
            finally:
                release.set()
                for worker in list(workers):
                    worker.join(5)
        self.assertEqual(peak, 4)
        self.assertCountEqual(calls, hashes[:7] + [hashes[8]])
        self.assertEqual(len(workers), 4)

    def test_worker_failure_releases_capacity_and_allows_retry(self):
        workers = []

        def launch(*, target, args, daemon):
            return SimpleNamespace(start=lambda: workers.append((target, args)))

        with (
            patch.object(self.bridge.threading, "Thread", side_effect=launch),
            patch.object(
                self.bridge, "file_torrent", side_effect=RuntimeError("private")
            ),
        ):
            self.assertEqual(self.add(self.first), "Ok.")
            target, args = workers.pop()
            target(*args)
        self.assertEqual(self.store.get(self.first)["state"], "error")
        self.assertNotIn("private", self.journal.read_text())
        self.synchronous_add(self.first)
        self.assertEqual(self.store.get(self.first)["state"], "stoppedUP")

    def test_batch_rollback_on_worker_start_or_journal_failure(self):
        with patch.object(
            self.bridge.threading.Thread, "start", side_effect=RuntimeError
        ):
            self.assertEqual(self.batch([self.first, self.second]), (503, "busy"))
        self.assertEqual(json.loads(self.journal.read_text()), {})
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.batch([self.first, self.second])
        self.assertEqual(self.store.all(), [])
        self.assertEqual(json.loads(self.journal.read_text()), {})

    def test_second_start_failure_publishes_nothing_and_batch_can_retry(self):
        started = []
        start = threading.Thread.start

        def fail_second(worker):
            if started:
                raise RuntimeError("no second worker")
            started.append(worker)
            start(worker)

        hashes = [self.first, self.second]
        with (
            patch.object(threading.Thread, "start", new=fail_second),
            patch.object(self.bridge, "file_torrent") as file_torrent,
        ):
            self.assertEqual(self.batch(hashes), (503, "busy"))
            (worker,) = started
            worker.join(5)
            self.assertFalse(worker.is_alive())
            file_torrent.assert_not_called()
        self.assertEqual(self.store.all(), [])
        self.assertEqual(json.loads(self.journal.read_text()), {})
        self.assertEqual(self.store.workers, 0)
        self.assertEqual(self.store.pending, {})

        workers = []

        def launch(*, target, args, daemon):
            return SimpleNamespace(start=lambda: workers.append((target, args)))

        with (
            patch.object(threading, "Thread", side_effect=launch),
            patch.object(self.bridge, "request", return_value=self.answer("retry")),
        ):
            self.assertEqual(self.batch(hashes), "Ok.")
            for target, args in workers:
                target(*args)
        for info_hash in hashes:
            self.assertEqual(self.store.get(info_hash)["state"], "stoppedUP")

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
        started = {name: threading.Event() for name in ("Old", "New")}
        release = {name: threading.Event() for name in started}
        workers = {}

        def mock_request(_url, payload, *_args, **_kwargs):
            name = payload["release_title"]
            workers[name] = threading.current_thread()
            started[name].set()
            if not release[name].wait(10):
                raise TimeoutError
            return self.answer(name.lower())

        with patch.object(self.bridge, "request", side_effect=mock_request):
            try:
                self.assertEqual(self.add(self.first, name="Old"), "Ok.")
                self.assertTrue(started["Old"].wait(5))
                self.delete(self.first)
                self.assertEqual(self.add(self.first, name="New"), "Ok.")
                self.assertFalse(started["New"].wait(0.2))
                self.assertEqual(self.add(self.first, name="Duplicate"), "Ok.")
                release["Old"].set()
                self.assertTrue(started["New"].wait(5))
                self.assertEqual(list(self.stage.iterdir()), [])
                self.assertEqual(self.store.get(self.first)["name"], "New")
                self.assertEqual(self.store.get(self.first)["state"], "metaDL")
            finally:
                for event in release.values():
                    event.set()
                for worker in list(workers.values()):
                    worker.join(5)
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


class FilingHistoryChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.bridge.LINK_ROOT.mkdir()
        self.store = self.bridge.Store(self.root / "torrents.json")

    def test_removed_history_waiters_drain_the_queued_grab(self):
        bridge = self.bridge
        fillers = [f"{i:040x}" for i in range(bridge.FILING_WORKERS)]
        new = "a" * 40
        waiting = threading.Event()
        wake = threading.Event()
        late = threading.Event()
        filed = threading.Event()
        workers = set()
        lock = threading.Lock()
        polls = []

        def pause(_seconds):
            with lock:
                workers.add(threading.current_thread())
                if len(workers) == bridge.FILING_WORKERS:
                    waiting.set()
            if not wake.wait(10):
                raise TimeoutError

        def metadata(_app, path):
            if path == "/movie/1":
                return {"title": "Synthetic"}
            if new.upper() in path:
                return {"records": [{"movieId": 1}]}
            polls.append(path)
            if wake.is_set():
                # Keep a stale re-poll from freeing a worker by accident.
                late.wait(10)
                raise TimeoutError
            return {}

        def submit(*_args, **_kwargs):
            filed.set()
            return {"files": [{"fuse_path": "movies/Sample.mkv", "size": 1}]}

        def claim(hashes):
            grabs = [(h, "Synthetic", None, "magnet:?xt=urn:btih:" + h) for h in hashes]
            self.assertTrue(self.store.claim(grabs, "radarr-cloud"))

        with (
            patch.object(bridge, "app_get", side_effect=metadata),
            patch.object(bridge.time, "sleep", side_effect=pause),
            patch.object(bridge, "request", side_effect=submit) as request,
        ):
            try:
                claim(fillers)
                self.assertTrue(waiting.wait(5))
                self.assertFalse(self.store.lock.locked())
                for key in fillers:
                    self.store.remove(key)
                claim([new])
                self.assertIn(new, self.store.pending)
                wake.set()
                self.assertTrue(filed.wait(2), "deleted jobs still occupy the workers")
            finally:
                wake.set()
                late.set()
                for worker in list(workers):
                    worker.join(5)
                    self.assertFalse(worker.is_alive())
        request.assert_called_once()
        self.assertEqual(len(polls), len(fillers))
        self.assertEqual(self.store.get(new)["state"], "stoppedUP")
        self.assertEqual(self.store.workers, 0)
        self.assertFalse(self.store.running)

    def test_removed_during_sonarr_settle_skips_optional_refresh(self):
        b = self.bridge
        key = "a" * 40
        with patch.object(b.time, "time", return_value=START):
            job = self.pending_job(self.store, key, "Synthetic", "sonarr-cloud")
        row = page(grab(1, downloadId=key))
        with (
            patch.object(b, "app_get", return_value=row) as get,
            patch.object(b.time, "sleep", side_effect=lambda _: self.store.remove(key)),
            patch.object(b, "request") as request,
        ):
            b.file_torrent(self.store, job, None, "magnet:?xt=fixture")
        get.assert_called_once()
        request.assert_not_called()
        self.assertIsNone(self.store.get(key))

    def test_late_history_does_not_file_or_cancel_a_same_hash_replacement(self):
        b = self.bridge
        key = "a" * 40
        old = self.pending_job(self.store, key, "Synthetic", "radarr-cloud")

        def history(_app, path):
            if path == "/movie/1":
                return {"title": "Synthetic"}
            self.store.remove(key)
            self.pending_job(self.store, key, "Synthetic", "radarr-cloud")
            return {"records": [{"movieId": 1}]}

        with (
            patch.object(b, "app_get", side_effect=history) as get,
            patch.object(
                b, "request", return_value=TorrentJobChecks.answer("new")
            ) as request,
        ):
            b.file_torrent(self.store, old, None, "magnet:?xt=fixture")
            get.assert_called_once()
            request.assert_not_called()
            new = self.store.torrents[key]
            self.assertIsNot(new, old)
            get.side_effect = [{"records": [{"movieId": 1}]}, {"title": "Synthetic"}]
            b.file_torrent(self.store, new, None, "magnet:?xt=fixture")
        request.assert_called_once()
        self.assertEqual(self.store.get(key)["state"], "stoppedUP")

    def test_removed_before_or_during_large_upload_stops_filing(self):
        b = self.bridge
        torrent, key = synthetic_torrent(b"7:privatei1e")
        for during_upload in (False, True):
            with self.subTest(during_upload=during_upload):
                job = self.pending_job(self.store, key, "Synthetic", "radarr-cloud")

                def metadata(_app, path, during_upload=during_upload):
                    if path == "/movie/1":
                        if not during_upload:
                            self.store.remove(key)
                        return {"title": "Synthetic"}
                    return {"records": [{"movieId": 1}]}

                def upload(*_args, **_kwargs):
                    self.store.remove(key)
                    return {"hash": key}

                with (
                    patch.object(b, "LIBRARY_BODY_LIMIT", 1),
                    patch.object(b, "app_get", side_effect=metadata),
                    patch.object(b, "request", side_effect=upload) as request,
                ):
                    b.file_torrent(self.store, job, torrent, None)
                self.assertEqual(request.call_count, int(during_upload))
                self.assertIsNone(self.store.get(key))

    def test_current_job_missing_history_still_fails(self):
        b = self.bridge
        key = "a" * 40
        job = self.pending_job(self.store, key, "Synthetic", "radarr-cloud")
        with (
            patch.object(b, "HISTORY_WAIT", -1),
            patch.object(b, "app_get", return_value={}),
            patch.object(b, "request") as request,
        ):
            b.file_torrent(self.store, job, None, "magnet:?xt=fixture")
        request.assert_not_called()
        self.assertEqual(self.store.get(key)["message"], "grab history unavailable")
        self.assertEqual(self.store.get(key)["state"], "error")
