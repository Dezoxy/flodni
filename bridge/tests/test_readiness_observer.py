"""Torrent mapping observations use only the existing add response."""

import json
import os
import threading
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import call, patch

from test_bridge import LocalBridgeTest
from test_torrent_alias import encode


class ReadinessObserverChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.journal = self.root / "torrents.json"
        self.torrent = encode(
            {b"info": {b"name": b"Fixture.S01E01E02.mkv", b"private": 1, b"length": 42}}
        )
        self.key = self.bridge.torrent_identity(self.torrent)[0]
        self.target = f"tv/Fixture/Season.01/Fixture_S01E01_{self.key[:8]}.mkv"
        self.answer = {
            "hash": self.key,
            "type": "tv",
            "files": [
                {
                    "fuse_path": self.target,
                    "size": 42,
                    "file_index": 1,
                    "season": 1,
                    "episode": 1,
                }
            ],
        }

    def configured(self, value):
        with patch.dict(os.environ, {"BRIDGE_TORRENT_READINESS": value}):
            return self.load_bridge()

    def file(self, bridge, answer, *, on_add=None, episode=1):
        bridge.LINK_ROOT.mkdir(exist_ok=True)
        store = bridge.Store(self.journal)
        job = self.pending_job(store, self.key, "Fixture", "sonarr-cloud")

        def add(*args, **kwargs):
            if on_add:
                on_add(store)
            return answer

        with (
            patch.object(
                bridge,
                "library_request",
                return_value={"type": "tv", "season": 1, "episode": episode},
            ),
            patch.object(bridge, "request", side_effect=add) as request,
        ):
            bridge.file_torrent(store, job, self.torrent, None)
        request.assert_called_once()
        self.assertEqual(
            request.call_args.args[0], bridge.FLODNI_URL + "/api/library/add"
        )
        return store

    def test_default_and_explicit_off_skip_the_observer(self):
        for bridge in (self.bridge, self.configured("0")):
            with patch.object(bridge, "torrent_readiness") as observer:
                store = self.file(bridge, self.answer)
            observer.assert_not_called()
            bridge.log.assert_called_once_with("Torrent filed (1 files)")
            self.assertEqual(store.get(self.key)["state"], "stoppedUP")

    def test_invalid_mode_aborts_before_recovery_but_does_not_break_cli(self):
        for value in ("", "1", "enforce ", "observe "):
            bridge = self.configured(value)
            with self.assertRaisesRegex(
                SystemExit, "^Invalid BRIDGE_TORRENT_READINESS setting$"
            ):
                bridge.main([])
            self.assertFalse(self.journal.exists())
            with patch.object(bridge, "show_counts") as show:
                bridge.main(["--stats"])
                show.assert_called_once_with()

    def test_observation_preserves_client_alias_and_legacy_journal(self):
        for answer, episode, verdict in (
            (self.answer, 1, "mapped_unread"),
            (self.answer | {"hash": "b" * 40}, 1, "inconclusive_identity"),
            (self.answer, 3, "inconclusive_manifest"),
        ):
            bridge = self.configured("observe")
            store = self.file(bridge, answer, episode=episode)
            self.assertEqual(
                bridge.log.call_args_list,
                [
                    call("Torrent filed (1 files)"),
                    call(f"Torrent mapping observation: {verdict}"),
                ],
            )
            handler = SimpleNamespace(store=store, reply=lambda body: body)
            (info,) = bridge.Bridge.api(handler, "torrents/info", {}, [])
            files = bridge.Bridge.api(handler, "torrents/files", {"hash": self.key}, [])
            self.assertEqual((info["state"], info["progress"]), ("stoppedUP", 1))
            self.assertGreater(info["completion_on"], 0)
            alias = Path(self.target).name.replace("E01_", "E01E02_")
            self.assertEqual(
                files,
                [{"index": 0, "name": alias, "size": 42, "progress": 1, "priority": 1}],
            )
            link = Path(info["content_path"]) / alias
            self.assertEqual(os.readlink(link), f"/cloud/virtual/{self.target}")
            row = store.get(self.key)
            fields = store.new_job(self.key, "Fixture", "sonarr-cloud").keys()
            self.assertEqual(
                set(row), fields | {"content_path", "completion_on", "files"}
            )
            self.assertEqual(json.loads(self.journal.read_text()), {self.key: row})
            self.assertEqual(self.bridge.Store(self.journal).get(self.key), row)

    def test_observer_failure_after_commit_cannot_fail_filing_or_leak_details(self):
        bridge = self.configured("observe")
        with patch.object(
            bridge, "torrent_readiness", side_effect=RuntimeError("Private")
        ):
            store = self.file(bridge, self.answer)
        self.assertEqual(store.get(self.key)["state"], "stoppedUP")
        self.assertEqual(
            bridge.log.call_args_list,
            [
                call("Torrent filed (1 files)"),
                call("Torrent mapping observation: inconclusive_unavailable"),
            ],
        )

    def test_deleted_job_cannot_report_for_same_hash_regrab(self):
        bridge = self.configured("observe")

        def replace(store):
            store.remove(self.key)
            self.pending_job(store, self.key, "Replacement", "sonarr-cloud")

        with patch.object(bridge, "torrent_readiness") as observer:
            store = self.file(bridge, self.answer, on_add=replace)
        observer.assert_not_called()
        bridge.log.assert_not_called()
        self.assertEqual(store.get(self.key)["state"], "metaDL")
        self.assertEqual(
            self.bridge.Store(self.journal).get(self.key)["state"], "error"
        )

    def test_slow_observation_leaves_other_jobs_and_client_polls_unblocked(self):
        bridge = self.configured("observe")
        bridge.LINK_ROOT.mkdir()
        store = bridge.Store(self.journal)
        other = "c" * 40
        started = threading.Event()
        release = threading.Event()
        finished = threading.Event()
        workers = {}
        locked = []
        check = bridge.torrent_readiness

        def observe(job, answer, **selection):
            key = job["hash"]
            workers[key] = threading.current_thread()
            if key == self.key:
                locked.append(store.lock.locked())
                started.set()
                release.wait(10)
                raise TimeoutError
            result = check(job, answer, **selection)
            finished.set()
            return result

        def submit(key):
            grab = (key, "Fixture", None, f"magnet:?xt=urn:btih:{key}")
            self.assertTrue(store.claim([grab], "sonarr-cloud"))

        second = self.answer["files"][0] | {
            "fuse_path": self.target.replace(self.key[:8], other[:8])
        }
        with (
            patch.object(bridge, "library_request", return_value={"type": "tv"}),
            patch.object(
                bridge,
                "request",
                side_effect=[
                    self.answer,
                    self.answer | {"hash": other, "files": [second]},
                ],
            ),
            patch.object(bridge, "torrent_readiness", side_effect=observe),
        ):
            try:
                submit(self.key)
                self.assertTrue(started.wait(5))
                self.assertEqual(locked, [False])
                submit(other)
                self.assertTrue(finished.wait(5))
                handler = SimpleNamespace(store=store, reply=lambda body: body)
                rows = bridge.Bridge.api(handler, "torrents/info", {}, [])
                self.assertEqual(
                    {row["hash"]: row["state"] for row in rows},
                    {self.key: "stoppedUP", other: "stoppedUP"},
                )
                self.assertTrue(workers[self.key].is_alive())
            finally:
                release.set()
                for worker in list(workers.values()):
                    worker.join(5)
        bridge.log.assert_any_call("Torrent mapping observation: mapped_unread")
        self.assertEqual(store.workers, 0)
