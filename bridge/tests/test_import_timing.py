"""Simulated import boundaries with real journal saves and a controlled clock."""

import json
import threading
from types import SimpleNamespace
from unittest.mock import patch

from test_dashboard_api import DashboardFixture
from test_readiness_checks import HASH, pack


class ImportTimingChecks(DashboardFixture):
    def setUp(self):
        super().setUp()
        self.b = b = self.bridge
        (b.LINK_ROOT / "sonarr-usenet").mkdir(parents=True)
        self.now = 0
        self.enterContext(
            patch.object(
                b.time, "perf_counter_ns", side_effect=lambda: self.now * 1_000_000
            )
        )
        self.server = SimpleNamespace(
            store=self.store, usenet=self.news, credentials=(), bridge_version="test"
        )
        b.Bridge.store = self.store
        b.Bridge.usenet = self.news
        self.observer = b.ClientHistoryObserver(b.staged_jobs, None)
        self.addCleanup(self.observer.close)

    def attempt(self):
        rows = self.b.dashboard_snapshot(self.server, self.b.Bridge.history)["jobs"]
        self.assertEqual(len(rows), 1)
        return rows[0].get("attempt")

    def test_exact_attempt_only_on_visible_live_rows(self):
        b = self.b
        with patch.object(b.time, "time", return_value=1700000000):
            first = self.torrent()
            tag = self.attempt()
            self.assertRegex(tag, r"^[0-9a-f]{32}$")
            self.assertNotIn(tag, HASH)
            self.assertIs(self.torrent(), first)
            self.assertEqual(self.attempt(), tag)
            self.server.credentials = (tag,)
            self.assertIsNone(self.attempt())
            self.server.credentials = ()
            self.store.fail(first, "failed")
            self.assertEqual(self.attempt(), tag)
            second = self.torrent()
            self.assertEqual(second["added_on"], first["added_on"])
            self.assertNotEqual(self.attempt(), tag)
            retry = self.attempt()
            self.store.complete(second, pack()["files"])
            self.assertEqual(self.attempt(), retry)
            self.assertNotIn(retry, self.store.path.read_text())
            self.store.remove(HASH)
            self.torrent()
            self.assertNotIn(self.attempt(), (None, tag, retry))

    def test_missing_randomness_and_unknown_or_hidden_jobs_have_no_attempt(self):
        b = self.b
        with patch.object(b.secrets, "token_hex", side_effect=OSError):
            row = b.LiveJob({"state": "metaDL"})
        self.assertIsNone(row.attempt)
        original = self.torrent()
        original["name"] = "Unsafe/path"
        self.assertIsNone(self.attempt())
        original.update(name="Fixture", state="other")
        self.assertIsNone(self.attempt())
        self.assertIsNone(b.LiveJob(original, dict(original)).attempt)

    def timing(self):
        jobs = self.b.dashboard_snapshot(self.server, self.b.Bridge.history)["jobs"]
        self.assertEqual(len(jobs), 1)
        return jobs[0].get("timing_ms")

    def torrent(self):
        with patch.object(threading.Thread, "start"):
            self.assertTrue(
                self.store.claim([(HASH, "Fixture", b"", None)], "radarr-cloud")
            )
        return self.store.torrents[HASH]

    def news_job(self):
        with patch.object(threading.Thread, "start"):
            return self.news.add("sonarr-usenet", "Fixture.nzb", b"sample")

    def poll(self, outcome, imported=0, failed=0, targets=1):
        result = self.b._history_result(outcome, targets, imported, failed)
        if targets:
            result["import_evidence"] = {
                "targets": targets,
                "imported": imported,
                "failed": failed,
                "ignored": 0,
            }
        self.assertTrue(self.observer._batch())
        with patch.object(self.b, "client_history", return_value=result) as lookup:
            self.observer._poll()
            lookup.assert_called_once()

    def test_request_body_and_durable_commit_both_count_before_staging(self):
        b = self.b
        handler = object.__new__(b.Bridge)
        handler.path = "/api/v2/torrents/add"
        handler.same_origin_write = handler.authorized = lambda: True
        handler.reply = lambda body: body

        def upload():
            self.now = 34
            return {
                "category": "radarr-cloud",
                "urls": "magnet:?xt=urn:btih:" + HASH + "&dn=Fixture",
            }, []

        handler.form = upload
        save = self.store.save

        def durable():
            save()
            self.now = 56

        with (
            patch.object(threading.Thread, "start"),
            patch.object(self.store, "save", durable),
        ):
            handler.do_POST()
        self.assertEqual(self.timing(), {"admission": 56, "staging": 0})
        self.now = 106
        job = self.torrent()  # A duplicate keeps the original claim.
        self.assertEqual(self.timing(), {"admission": 56, "staging": 50})
        self.store.complete(job, pack()["files"])
        self.now = 210
        expected = {"admission": 56, "staging": 50}
        with patch.object(b.time, "time", return_value=1):
            self.assertEqual(self.timing(), expected)
        with self.listener():
            summary = self.read()["jobs"][0]
            self.assertEqual(summary["timing_ms"], expected)
            self.assertEqual(summary["attempt"], self.attempt())
            status, _, text = self.request(
                "/api/dashboard/v1/imports", headers=[self.auth, ("X-Flodni-Page", "0")]
            )
            self.assertEqual(status, 200)
            self.assertEqual(json.loads(text)["jobs"][0]["timing_ms"], expected)
            self.assertEqual(json.loads(text)["jobs"][0]["attempt"], summary["attempt"])
        self.assertNotIn("timing", self.store.path.read_text())
        self.server.store = b.Store(self.store.path)
        self.assertIsNone(self.attempt())
        self.assertIsNone(self.timing())

    def test_staged_until_first_matching_observation_even_without_dashboard_reads(self):
        b = self.b
        uid = self.news_job()
        tag = self.attempt()
        self.assertRegex(tag, r"^[0-9a-f]{32}$")
        self.assertNotIn(tag, uid)
        self.now = 1500
        self.assertEqual(self.news_job(), uid)
        self.assertEqual(self.timing(), {"admission": 0, "staging": 1500})
        answer = {
            "id": "a" * 64,
            "files": [{"path": "usenet/" + "a" * 64 + "/Sample.mkv", "size": 1}],
        }
        with patch.object(b, "submit_nzb", return_value=answer):
            self.news.file(uid, b"sample")
        base = {"admission": 0, "staging": 1500}
        self.assertEqual(self.attempt(), tag)
        self.now = 1600
        self.assertEqual(self.timing(), base)
        b.Bridge.history = self.observer
        self.assertEqual(self.timing(), base)
        for args in (
            ("unknown", 0, 0, 0),
            ("unavailable", 0, 0, 0),
            ("partial", 1, 0, 2),
            ("mixed", 1, 1, 2),
        ):
            self.poll(*args)
            self.assertEqual(self.timing(), base)
        self.poll("unknown", targets=2)
        self.assertEqual(self.timing(), {**base, "waiting": 100})
        self.now = 1800
        self.assertEqual(self.timing(), {**base, "waiting": 300})
        self.poll("imported", 2, 0, 2)
        self.now = 2500
        self.poll("imported", 2, 0, 2)
        self.assertEqual(self.timing(), {**base, "confirmation": 300})
        with patch.object(b.time, "monotonic", return_value=b.time.monotonic() + 301):
            self.assertEqual(self.timing(), base)
        self.poll("failed", 0, 2, 2)
        self.assertEqual(self.timing(), base)
        self.poll("unknown", targets=2)
        self.assertEqual(self.timing(), base)
        self.poll("imported", 2, 0, 2)
        self.assertEqual(self.timing(), {**base, "confirmation": 300})
        self.assertEqual(self.attempt(), tag)
        self.server.usenet = b.Usenet("synthetic")
        self.assertIsNone(self.attempt())
        self.assertIsNone(self.timing())

    def test_failed_claim_retry_and_removal_during_observation(self):
        original = self.torrent()
        self.now = 5000
        self.store.fail(original, "failed")
        self.assertEqual(self.timing(), {"admission": 0})
        retry = self.torrent()
        self.assertFalse(self.store.complete(original, pack()["files"]))
        self.assertEqual(self.timing(), {"admission": 0, "staging": 0})
        self.store.complete(retry, pack()["files"])
        self.b.Bridge.history = self.observer
        self.poll("failed", 0, 1)
        self.now += 123
        self.assertEqual(
            self.timing(), {"admission": 0, "staging": 0, "confirmation": 0}
        )

        def replace(*_args, **_kwargs):
            self.store.remove(HASH)
            self.store.complete(self.torrent(), pack()["files"])
            return self.b._history_result("failed", 1, failed=1)

        self.assertTrue(self.observer._batch())
        with patch.object(self.b, "client_history", side_effect=replace):
            self.observer._poll()
        self.assertEqual(self.timing(), {"admission": 0, "staging": 0})
        self.now += 12
        self.poll("failed", 0, 1)
        self.assertEqual(
            self.timing(), {"admission": 0, "staging": 0, "confirmation": 12}
        )

    def test_held_or_failed_staging_never_starts_confirmation(self):
        uid = self.news_job()
        self.now = 100
        with patch.object(self.b, "submit_nzb", side_effect=TimeoutError):
            self.news.file(uid, b"sample")
        self.assertEqual(self.timing(), {"admission": 0})
        self.news.remove({"value": uid})
        job = self.torrent()
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.store.complete(job, pack()["files"])
        self.now += 3
        self.assertEqual(self.timing(), {"admission": 0, "staging": 3})
        self.store.hold_locked(job)
        self.assertEqual(self.timing(), {"admission": 0})

    def test_clock_failure_never_changes_admission_or_staging(self):
        with patch.object(self.b.time, "perf_counter_ns", side_effect=OSError):
            job = self.torrent()
            self.assertTrue(self.store.complete(job, pack()["files"]))
            self.assertIsNone(self.timing())
            self.store.remove(HASH)
            uid = self.news_job()
            self.assertIn(uid, self.news.jobs)
            self.assertIsNone(self.timing())

    def test_readiness_replacements_share_one_claim(self):
        b = self.b
        b.TORRENT_READINESS = "enforce"
        self.server.store = self.store = b.Store(self.store.path)
        with patch.object(threading.Thread, "start"), patch.object(b.time, "sleep"):
            self.store.claim([(HASH, "Fixture", b"", None)], "sonarr-cloud")
        job = self.store.torrents[HASH]
        tag = self.attempt()
        self.assertRegex(tag, r"^[0-9a-f]{32}$")
        self.now = 12
        self.store.defer(job, pack(), {"season": 1}, None)
        gate = self.store.gate
        with patch.object(gate.checks, "submit", return_value=True):
            gate.tick()
        job = self.store.torrents[HASH]
        self.now = 30
        self.assertEqual(self.timing(), {"admission": 0, "staging": 30})
        self.assertTrue(self.store.complete(job, pack()["files"], verified=True))
        self.assertEqual(self.attempt(), tag)
        self.now += 3
        self.assertEqual(self.timing(), {"admission": 0, "staging": 30})

    def test_failed_directory_sync_has_no_successful_release_time(self):
        b = self.b
        job = self.torrent()
        with (
            patch.object(b, "save_journal", side_effect=b.JournalPublished),
            self.assertRaises(b.JournalPublished),
        ):
            self.store.complete(job, pack()["files"])
        self.assertTrue(self.store.paused)
        self.assertIsNone(self.timing())
