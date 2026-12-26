"""Count only durable removals of proven live claims, using synthetic jobs."""

import contextlib
import json
import queue
import threading
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_readiness_checks import HASH, pack


class RemovalChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.b = self.bridge
        (self.b.LINK_ROOT / "sonarr-usenet").mkdir(parents=True)
        self.path = self.root / "torrents.json"
        self.restart()

    def restart(self):
        self.store = self.b.Store(self.path)
        self.news = self.b.Usenet("synthetic")
        self.server = SimpleNamespace(
            store=self.store, usenet=self.news, credentials=(), bridge_version="test"
        )

    def assert_counts(self, torrent=0, usenet=0):
        got = self.b.dashboard_snapshot(self.server, None)["removals"]
        self.assertEqual(
            got,
            {
                "torrent_before_staging": torrent,
                "usenet_before_staging": usenet,
            },
        )
        self.assertTrue(all(type(v) is int and 0 <= v < 2**53 for v in got.values()))

    def torrent(self):
        with patch.object(threading.Thread, "start"):
            self.assertTrue(
                self.store.claim(
                    [(HASH, "Private", None, "magnet:?xt=fixture")], "radarr-cloud"
                )
            )
        return self.store.torrents[HASH]

    def nzb(self, payload=b"private"):
        with patch.object(threading.Thread, "start"):
            return self.news.add("sonarr-usenet", "Private.nzb", payload)

    def test_only_committed_delete_counts_and_retry_is_idempotent(self):
        job = self.torrent()
        uid = self.nzb()
        self.assertIs(job, self.torrent())
        self.assertEqual(uid, self.nzb())
        self.news.remove({"value": uid, "category": "radarr-usenet"})
        with patch.object(self.b, "save_journal", side_effect=OSError):
            with self.assertRaises(OSError):
                self.store.remove(HASH)
            with self.assertRaises(OSError):
                self.news.remove({"value": uid})
        self.assert_counts()
        with (
            patch.object(self.b, "count", side_effect=AssertionError),
            patch.object(self.b, "client_history", side_effect=AssertionError),
        ):
            for _ in range(2):
                self.store.remove(HASH, delete_files=True)
                self.news.remove({"value": uid, "del_files": "1"})
        # A late worker releases its slot without probing a removed claim.
        self.news.file(uid, b"private")
        snapshot = self.b.dashboard_snapshot(self.server, None)
        self.assertEqual(snapshot["usenet_activity"]["journal_failure"], 1)
        self.assertEqual(snapshot["usenet_activity"]["slots_active"], 0)
        self.assertEqual(snapshot["usenet_activity"]["probe_count"], 0)
        self.assert_counts(1, 1)
        for path in (self.path, self.news.path):
            self.assertEqual(json.loads(path.read_text()), {})
        self.assertFalse((self.root / "stats.json").exists())
        self.restart()
        self.assert_counts()

    def test_stale_workers_and_separate_regrab(self):
        first = self.torrent()
        uid = self.nzb()
        self.store.remove(HASH)
        new = self.torrent()
        self.assertIsNot(new, first)
        self.assertFalse(self.store.fail(first, "old"))
        self.assertFalse(self.store.complete(first, pack()["files"]))

        def remove_during_probe(_payload):
            self.news.remove({"value": uid})
            raise TimeoutError

        with patch.object(self.b, "submit_nzb", side_effect=remove_during_probe):
            self.news.file(uid, b"private")
        self.assert_counts(1, 1)
        self.store.remove(HASH)
        self.assert_counts(2, 1)

    def test_legacy_recovered_failed_and_held_are_not_live_claims(self):
        self.pending_job(self.store, HASH, "Private", "radarr-cloud")
        self.store.remove(HASH)
        uid = self.nzb()
        self.torrent()
        self.restart()
        self.news.remove({"value": uid})
        self.store.remove(HASH)
        self.store.fail(self.torrent(), "failed")
        self.store.remove(HASH)
        for error in (OSError("private"), self.b.UnsupportedNZB("rejected")):
            uid = self.nzb()
            with patch.object(self.b, "submit_nzb", side_effect=error):
                self.news.file(uid, b"private")
            self.news.remove({"value": uid})
        self.assert_counts()

    def test_staged_deletes_keep_independent_import_and_unknown_finals(self):
        self.store.complete(self.torrent(), pack()["files"])
        uid = self.nzb()
        with patch.object(
            self.b,
            "submit_nzb",
            return_value={
                "id": "a" * 64,
                "files": [{"path": "usenet/" + "a" * 64 + "/Private.mkv", "size": 1}],
            },
        ):
            self.news.file(uid, b"private")
        finals = queue.Queue()
        observer = self.b.ClientHistoryObserver(
            lambda _offset, _limit: [],
            lambda cat, result, **_: finals.put((cat, result["outcome"])),
        )
        self.addCleanup(observer.close)
        self.b.Bridge.history = observer
        with patch.object(
            self.b,
            "client_history",
            side_effect=[
                self.b._history_result("imported", 1, 1),
                self.b._history_result("unknown"),
            ],
        ):
            observer.start()
            self.store.remove(HASH)
            self.news.remove({"value": uid})
            self.assertEqual(finals.get(timeout=3), ("radarr-cloud", "imported"))
            self.assertEqual(finals.get(timeout=3), ("sonarr-usenet", "unknown"))
        self.assert_counts()

    def test_enforcement_claim_survives_readiness_pass_but_not_recovery(self):
        self.b.TORRENT_READINESS = "enforce"
        for restart in (False, True):
            self.restart()
            with (
                patch.object(threading.Thread, "start"),
                patch.object(self.b.time, "sleep"),
            ):
                self.store.claim(
                    [(HASH, "Private", None, "magnet:?xt=fixture")], "sonarr-cloud"
                )
            job = self.store.torrents[HASH]
            self.store.defer(job, pack(), {"season": 1}, None)
            gate = self.store.gate
            with (
                gate.checks,
                patch.object(self.b, "mounted_header", return_value="timeout"),
            ):
                gate.tick()
                gate.checks.queue.join()
            if restart:
                self.restart()
            self.assertEqual(self.store.torrents[HASH]["state"], "checkingDL")
            self.store.remove(HASH)
            self.assert_counts(0 if restart else 1)

    def test_no_classification_after_uncertain_publication(self):
        job = self.torrent()
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.store.complete(job, pack()["files"])
        self.store.remove(HASH)
        self.assert_counts()

    def test_sab_queued_rollback_after_link_creation_is_not_positive_evidence(self):
        uid = self.nzb()
        updating = self.news.outcomes.updating
        save = self.news.save
        interrupted = []

        @contextlib.contextmanager
        def delete_between_rollback_and_hold(lock):
            try:
                with updating(lock):
                    yield
            except OSError:
                interrupted.append(self.news.jobs[uid]["status"])
                with patch.object(self.news, "save", side_effect=save):
                    self.news.remove({"value": uid})
                raise

        with (
            patch.object(
                self.news.outcomes, "updating", delete_between_rollback_and_hold
            ),
            patch.object(self.news, "save", side_effect=OSError),
            patch.object(
                self.b,
                "submit_nzb",
                return_value={
                    "id": "a" * 64,
                    "files": [
                        {"path": "usenet/" + "a" * 64 + "/Private.mkv", "size": 1}
                    ],
                },
            ),
        ):
            self.news.file(uid, b"private")
        self.assertEqual(interrupted, ["Queued"])
        self.assertNotIn(uid, self.news.jobs)
        self.assert_counts()

    def test_replaced_row_with_identical_fields_is_ambiguous(self):
        job = self.torrent()
        with self.store.lock:
            self.store.persist(HASH, dict(job))
        uid = self.nzb()
        with self.news.lock:
            self.news.jobs[uid] = dict(self.news.jobs[uid])
            self.news.save()
        self.store.remove(HASH)
        self.news.remove({"value": uid})
        self.assert_counts()

    def test_contradictory_evidence_fails_closed_even_for_the_original_row(self):
        job = self.torrent()
        uid = self.nzb()
        with self.store.lock:
            job.update(state="stoppedDL")
        with self.news.lock:
            self.news.jobs[uid].update(status="Paused")
        self.store.remove(HASH)
        self.news.remove({"value": uid})
        self.assert_counts()

    def test_counters_saturate_and_missing_backend_is_omitted(self):
        self.store.outcomes.removed_before_staging = 2**53 - 1
        self.torrent()
        self.store.remove(HASH)
        self.assert_counts(2**53 - 1, 0)
        self.server.usenet = None
        self.assertEqual(
            self.b.dashboard_snapshot(self.server, None)["removals"],
            {"torrent_before_staging": 2**53 - 1},
        )
