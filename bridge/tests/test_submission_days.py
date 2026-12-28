"""Submission-day cohorts use synthetic journals and client history only."""

import json
import os
import threading
from datetime import date, timedelta
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_journal_durability import ANSWER, GRABS, HASH, NEWS, TORRENT


class SubmissionDays(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.b = self.bridge
        self.today = date(2027, 1, 1)
        self.enterContext(
            patch.object(self.b, "stats_day", side_effect=lambda: self.today)
        )
        self.enterContext(patch.object(self.b.time, "time", return_value=1800000000))
        self.enterContext(patch.object(self.b.time, "sleep"))
        self.fd = os.open(self.root, os.O_DIRECTORY)
        self.addCleanup(os.close, self.fd)
        (self.b.LINK_ROOT / NEWS).mkdir(parents=True)
        self.path = self.root / "submissions.json"
        self.boot()

    def boot(self):
        b = self.b
        b.Bridge.submissions = self.stats = b.SubmissionDays(self.fd)
        self.store = b.Store(self.root / "torrents.json")
        self.news = b.Usenet("synthetic")
        self.stats.restored()

    def grab(self):
        with patch.object(threading.Thread, "start"):
            self.assertTrue(self.store.claim(GRABS, TORRENT))
        return self.store.torrents[HASH]

    def stage(self):
        return self.store.complete(
            self.grab(), [{"fuse_path": "tv/fixture.mkv", "size": 1}]
        )

    def add(self, data=b"body"):
        with patch.object(threading.Thread, "start"):
            return self.news.add(NEWS, "Fixture.nzb", data)

    def totals(self, category=TORRENT, day="2027-01-01", **expected):
        counts = dict.fromkeys(
            (
                "accepted",
                "pending",
                "imported",
                "mixed",
                "partial",
                "failed",
                "unknown",
            ),
            0,
        )
        counts.update(expected)
        rows = self.stats.snapshot()["rows"]
        app, protocol = self.b.DASHBOARD_SOURCES[category]
        self.assertIn(
            {"app": app, "protocol": protocol, "day": day, "counts": counts}, rows
        )

    def observer(self, capacity=4):
        b = self.b
        observer = b.Bridge.history = b.ClientHistoryObserver(
            lambda *_: [], b.count_client_history, capacity=capacity
        )
        self.addCleanup(observer.close)
        return observer

    def drain(self, observer, *outcomes):
        with patch.object(
            observer, "_read", side_effect=[self.b._history_result(k) for k in outcomes]
        ):
            observer.start()
            self.assertTrue(observer.close())

    def test_exact_finals_cross_midnight_same_second_regrab_and_overflow(self):
        observer = self.observer(2)
        first = self.stage()
        self.assertIs(self.grab(), first)
        self.today += timedelta(days=1)
        self.store.remove(HASH)
        second = self.stage()
        self.assertEqual(second["added_on"], first["added_on"])
        self.store.remove(HASH)
        self.stage()
        self.store.remove(HASH)
        self.stage()
        self.totals(accepted=1, unknown=1)
        self.drain(observer, "imported", "failed")
        self.totals(accepted=1, imported=1)
        self.totals(day="2027-01-02", accepted=3, pending=1, failed=1, unknown=1)

    def test_only_durable_claims_real_retry_and_premature_removal(self):
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.grab()
        with (
            patch.object(self.news, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.add()
        self.assertEqual(self.stats.snapshot()["rows"], [])
        self.store.fail(self.grab(), "failed")
        self.today += timedelta(days=1)
        self.grab()
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.store.remove(HASH)
        self.totals(accepted=1, failed=1)
        self.totals(day="2027-01-02", accepted=1, pending=1)
        self.store.remove(HASH)
        self.totals(day="2027-01-02", accepted=1, unknown=1)

    def test_nzb_duplicate_busy_rejection_hold_and_late_import(self):
        observer = self.observer()
        uid = self.add()
        self.assertEqual(uid, self.add())
        other = self.add(b"second")
        self.assertIsNone(self.add(b"busy"))
        with patch.object(
            self.b, "submit_nzb", side_effect=self.b.UnsupportedNZB("rejected")
        ):
            self.news.file(other, b"second")
        with patch.object(self.b, "submit_nzb", side_effect=OSError):
            self.news.file(self.add(b"second"), b"second")
        self.totals(NEWS, accepted=3, pending=2, failed=1)
        self.today += timedelta(days=1)
        with patch.object(self.b, "submit_nzb", return_value=ANSWER):
            self.news.file(uid, b"body")
        self.news.remove({"value": uid})
        self.drain(observer, "mixed")
        self.totals(NEWS, accepted=3, pending=1, failed=1, mixed=1)

    def test_clean_restart_rebinds_only_exact_journal(self):
        self.stage()
        self.add()
        with self.stats.writer():
            pass
        self.assertEqual(self.path.stat().st_mode & 0o777, 0o600)
        raw = self.path.read_text()
        for value in (HASH, "Fixture", str(self.root), *self.news.jobs):
            self.assertNotIn(value, raw)
        self.boot()
        self.totals(accepted=1, pending=1)
        self.totals(NEWS, accepted=1, pending=1)
        observer = self.observer()
        self.store.remove(HASH)
        self.drain(observer, "partial")
        self.totals(accepted=1, partial=1)
        self.stats.flush()
        self.boot()
        self.totals(accepted=1, partial=1)
        self.today += timedelta(days=30)
        self.stats.flush()
        self.assertEqual(self.stats.snapshot()["rows"], [])
        self.assertNotIn("2027-01-01", self.path.read_text())

    def test_previous_version_replaced_even_identical_journal(self):
        self.stage()
        self.stats.flush()
        path = self.store.path
        clone = path.with_suffix(".copy")
        clone.write_bytes(path.read_bytes())
        clone.chmod(0o600)
        clone.replace(path)
        self.boot()
        observer = self.observer()
        self.store.remove(HASH)
        self.drain(observer, "imported")
        self.totals(accepted=1, unknown=1)

    def test_history_disabled_and_interrupted_torrent(self):
        self.stage()
        self.store.remove(HASH)
        self.grab()
        self.stats.flush()
        self.boot()
        self.totals(accepted=2, failed=1, unknown=1)

    def test_unsafe_or_changed_record_does_not_stop_filing(self):
        self.grab()
        self.stats.flush()
        saved = self.path.read_bytes()
        self.path.write_bytes(b'{"version":1,"version":1}')
        self.store.remove(HASH)
        self.stats.flush()
        self.assertTrue(self.stats.degraded)
        self.boot()
        self.grab()
        self.stats.flush()
        self.assertTrue(self.stats.degraded)
        self.assertEqual(self.path.read_bytes(), b'{"version":1,"version":1}')
        self.path.write_bytes(saved)
        self.path.chmod(0o644)
        self.boot()
        self.assertTrue(self.stats.degraded)
        self.path.unlink()
        self.path.symlink_to(self.store.path)
        self.boot()
        self.assertTrue(self.stats.degraded)
        self.assertTrue(self.path.is_symlink())

    def test_original_claim_day_before_the_durable_midnight_boundary(self):
        save = self.b.save_journal
        now = 0

        def delayed(*args, **kwargs):
            nonlocal now
            self.today += timedelta(days=1)
            stamp = save(*args, **kwargs)
            now += 17_000_000
            return stamp

        with (
            patch.object(self.b, "save_journal", side_effect=delayed),
            patch.object(self.b.time, "perf_counter_ns", side_effect=lambda: now),
        ):
            torrent = self.grab()
            uid = self.add()
        # Claim days precede each save, but admission includes the durable write.
        self.assertEqual(torrent.admission, (0, 17_000_000))
        self.assertEqual(self.news.jobs[uid].admission, (17_000_000, 34_000_000))
        self.totals(accepted=1, pending=1)
        self.totals(NEWS, day="2027-01-02", accepted=1, pending=1)

    def test_bound_and_abandoned_client_final(self):
        with patch.object(self.b, "SUBMISSION_MAX", 1):
            self.grab()
            with patch.object(threading.Thread, "start"):
                self.assertTrue(self.store.claim([("d" * 40, *GRABS[0][1:])], TORRENT))
        self.totals(accepted=2, pending=1, unknown=1)
        observer = self.observer()
        self.stage()
        self.store.remove(HASH)
        self.drain(observer, "unavailable")
        self.totals(accepted=2, unknown=2)

    def test_readiness_row_changes_resume_and_hold(self):
        from test_readiness_checks import pack

        self.b.TORRENT_READINESS = "enforce"
        self.boot()
        category = "sonarr-cloud"
        with patch.object(threading.Thread, "start"):
            self.assertTrue(self.store.claim(GRABS, category))
        self.store.defer(self.store.torrents[HASH], pack(), {"season": 1}, None)
        self.stats.flush()
        self.boot()
        self.totals(category, accepted=1, pending=1)
        with (
            patch.object(self.b, "mounted_header", return_value="sampled"),
            self.store.gate.checks,
        ):
            self.store.gate.tick()
            self.store.gate.checks.queue.join()
        self.assertEqual(self.store.torrents[HASH]["state"], "stoppedUP")
        observer = self.observer()
        self.store.remove(HASH)
        self.drain(observer, "imported")
        self.totals(category, accepted=1, imported=1)
        self.grab()
        self.stats.flush()
        self.boot()
        self.assertEqual(self.store.torrents[HASH]["state"], "stoppedDL")
        self.totals(accepted=1, pending=1)

    def test_bad_evidence_never_rewritten(self):
        self.grab()
        self.stats.flush()
        raw = self.path.read_bytes()
        for change in ("token", "count", "extra", "type", "future"):
            obj = json.loads(raw)
            row = obj["days"]["2027-01-01"][TORRENT]
            if change == "count":
                row["accepted"] = 2
            elif change == "type":
                row["accepted"] = True
            elif change == "extra":
                row["private"] = 0
            elif change == "future":
                obj["days"]["2030-01-01"] = obj["days"].pop("2027-01-01")
            else:
                tokens = obj["active"]["Torrent"][1]
                tokens["0" * 64] = tokens.pop(next(iter(tokens)))
            damaged = json.dumps(obj).encode()
            self.path.write_bytes(damaged)
            self.boot()
            self.assertTrue(self.stats.degraded, change)
            self.stats.flush()
            self.assertEqual(self.path.read_bytes(), damaged)

    def test_ledger_writer_never_holds_journal_or_analytics_lock(self):
        self.grab()
        save = self.b.save_journal

        def interleave(path, rows, **kwargs):
            if path == self.path:
                self.assertFalse(self.store.lock.locked())
                self.assertFalse(self.stats.lock.locked())
                self.store.remove(HASH)
            return save(path, rows, **kwargs)

        with patch.object(self.b, "save_journal", side_effect=interleave):
            self.stats.flush()
        self.assertTrue(self.stats.dirty)
        self.stats.flush()
        self.boot()
        self.totals(accepted=1, unknown=1)

    def test_confirmed_held_failure_and_unknown_when_removed_early(self):
        observer = self.observer()
        uid = self.add()
        with patch.object(self.b, "submit_nzb", side_effect=TimeoutError):
            self.news.file(uid, b"body")
        self.news.remove({"value": uid})
        self.news.remove({"value": self.add(b"other")})
        self.drain(observer, "failed")
        self.totals(NEWS, accepted=2, unknown=1, failed=1)

    def test_preexisting_jobs_and_uncertain_admission_are_never_counted(self):
        from test_journal_durability import fail_sync

        with patch.object(self.b.Bridge, "submissions", None):
            self.stage()
        self.boot()
        observer = self.observer()
        self.store.remove(HASH)
        self.drain(observer, "imported")
        with fail_sync(), self.assertRaises(self.b.JournalPublished):
            self.grab()
        self.assertEqual(self.stats.snapshot()["rows"], [])
        self.stats.flush()
        self.boot()
        self.assertEqual(self.stats.snapshot()["rows"], [])

    def test_paused_after_optional_sync_error(self):
        from test_journal_durability import fail_sync

        self.grab()
        with fail_sync():
            self.stats.flush()
        self.assertTrue(self.stats.degraded)
        self.assertFalse(any(self.stats.live.values()))
        self.assertFalse(self.stats.previous)
        self.assertFalse(self.stats.generations)
        self.assertFalse(self.stats.lock.locked())
        saved = self.path.read_bytes()
        self.store.remove(HASH)
        self.grab()
        self.stats.flush()
        self.assertEqual(saved, self.path.read_bytes())
        self.assertIsNone(self.stats.snapshot())

    def test_failed_outcome_replaced_before_save_stays_unknown(self):
        job = self.grab()
        with (
            patch.object(self.store, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.store.fail(job, "failed")
        self.grab()
        self.totals(accepted=2, unknown=1, pending=1)
        self.store.fail(self.store.torrents[HASH], "failed")
        self.totals(accepted=2, unknown=1, failed=1)
