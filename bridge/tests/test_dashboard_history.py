"""Private Bridge history, using synthetic counters and a loopback listener."""

import contextlib
import http.client
import json
import os
import time
from datetime import date, timedelta
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_dashboard_api import PATH, free_port


class DashboardHistoryChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        b = self.bridge
        self.today = date(2027, 1, 1)
        self.enterContext(patch.object(b, "stats_day", side_effect=lambda: self.today))
        directory = os.open(self.root, os.O_DIRECTORY)
        self.addCleanup(os.close, directory)
        b.Bridge.counts = self.counts = b.DailyCounts(directory)
        self.store = b.Store(self.root / "torrents.json")
        self.news = b.Usenet("a" * 32, directory)
        self.port = free_port()
        os.environ.update(BRIDGE_UI_PORT=str(self.port), BRIDGE_DASHBOARD_API="1")
        self.token = "T" * 32
        (self.root / "bridge-dashboard-token").write_text(self.token)
        self.enterContext(b.status_listener(self.store, self.news, "synthetic-api"))

    def read(self):
        with contextlib.closing(
            http.client.HTTPConnection("127.0.0.1", self.port, timeout=3)
        ) as client:
            client.request(
                "GET", PATH, headers={"Authorization": "Bearer " + self.token}
            )
            with client.getresponse() as response:
                self.assertEqual(response.status, 200)
                self.assertEqual(response.headers["Cache-Control"], "no-store")
                body = response.read()
                self.assertLessEqual(len(body), 256 << 10)
                return json.loads(body)

    def test_calendar_window_and_distinct_app_protocol_and_outcome_counts(self):
        today = self.today.isoformat()
        last = (self.today - timedelta(days=29)).isoformat()
        expired = (self.today - timedelta(days=30)).isoformat()
        cloud = {"posts": 3, "items": 5, "jobs": 2, "retries": 1, "failed": 1}
        news = {
            "staged": 1,
            "held": 2,
            "rejected": 3,
            "client_imported_jobs": 1,
            "client_imported_rows": 6,
            "client_grabbed_rows": 6,
            "client_unavailable_jobs": 2,
            "client_overflow_jobs": 1,
        }
        self.counts.days = {
            expired: {"sonarr-cloud": {"jobs": 999}},
            last: {"sonarr-cloud": {**cloud, "info_polls": 12}},
            today: {
                "radarr-usenet": {**news, "queue_polls": 5, "busy_uploads": 2},
                "unknown-usenet": {"history_polls": 4},
                "sonarr-cloud": {"info_polls": 3},
            },
        }
        self.assertIsNone(self.bridge.Bridge.history)
        with (
            patch.object(self.counts, "save", side_effect=AssertionError) as save,
            patch.object(
                self.bridge, "read_counts", side_effect=AssertionError
            ) as read,
            patch.object(
                self.bridge, "client_history", side_effect=AssertionError
            ) as client,
        ):
            self.assertEqual(
                self.read()["history"],
                {
                    "status": "ok",
                    "today": today,
                    "rows": [
                        {
                            "day": today,
                            "app": "radarr",
                            "protocol": "usenet",
                            "counts": news,
                        },
                        {
                            "day": last,
                            "app": "sonarr",
                            "protocol": "torrent",
                            "counts": cloud,
                        },
                    ],
                },
            )
            self.today += timedelta(days=1)
            history = self.read()["history"]
            self.assertEqual(history["today"], "2027-01-02")
            self.assertEqual([row["day"] for row in history["rows"]], [today])
            self.assertIn(expired, self.counts.days)
            for fn in (save, read, client):
                fn.assert_not_called()

    def test_offline_busy_degraded_and_no_observations_leave_jobs_visible(self):
        self.store.torrents["row"] = self.store.new_job(
            "f" * 40, "Film", "radarr-cloud"
        )
        # Samples from separate HTTP requests may span a second.
        self.enterContext(
            patch.object(self.bridge.time, "time", return_value=1800000000)
        )
        with patch.object(self.bridge.Bridge, "counts", None):
            baseline = self.read()
            self.assertNotIn("history", baseline)
        self.assertEqual(baseline["jobs"][0]["title"], "Film")

        def check(status):
            result = self.read()
            self.assertEqual(
                result.pop("history"),
                {
                    "status": status,
                    "today": self.today.isoformat(),
                    "rows": [],
                },
            )
            self.assertEqual(result, baseline)

        check("ok")
        self.counts.record("radarr-cloud", posts=1)
        with self.counts.lock:
            check("busy")
        with patch.object(self.counts, "degraded", True):
            check("degraded")
        self.assertEqual(self.read()["history"]["status"], "ok")

    def test_bad_rows_cannot_leak_or_publish_a_partial_history(self):
        today = self.today.isoformat()
        for bad in (
            {"private": {"posts": 1}},
            {"sonarr-cloud": {"private": 2}},
            {"sonarr-cloud": {"held": 1}},
            {"radarr-usenet": {"posts": "private"}},
            {"radarr-usenet": {"posts": 1 << 53}},
            {"radarr-usenet": {"posts": True}},
            {"radarr-usenet": {"posts": 0}},
            {},
            None,
        ):
            self.counts.days = {
                today: {"sonarr-cloud": {"posts": 1}},
                "2026-12-31": bad,
            }
            with self.subTest(bad=bad):
                self.assertEqual(
                    self.read()["history"],
                    {"status": "degraded", "today": today, "rows": []},
                )
                self.assertFalse(self.counts.lock.locked())
        for key in ("private", "2027-01-02", "20270101"):
            self.counts.days = {key: {"sonarr-cloud": {"posts": 1}}}
            self.assertEqual(self.read()["history"]["status"], "degraded")

    def test_full_snapshot_fits_dashboard_body_limit_and_includes_all_categories(self):
        b = self.bridge
        largest = (1 << 53) - 1
        self.store.outcomes.removed_before_staging = largest
        self.news.outcomes.removed_before_staging = largest
        self.news.activity.record(
            **dict.fromkeys(b.ADMISSION_EVENTS, largest),
            wait_ms=largest,
            probe_ms=largest,
            wait_count=largest,
            probe_count=largest,
        )
        self.counts.days = {
            (self.today - timedelta(days=i)).isoformat(): {
                category: {event: largest for event in b.STATS_EVENTS[category]}
                for category in (*b.CATEGORIES, *b.USENET_CATEGORIES)
            }
            for i in range(30)
        }
        b.Bridge.submissions = submissions = b.SubmissionDays(self.counts.directory)
        submissions.days = {
            day: {
                category: {
                    **dict.fromkeys(b.SUBMISSION_FIELDS, largest // 6),
                    "accepted": largest,
                    "pending": largest // 6 + largest % 6,
                }
                for category in groups
            }
            for day, groups in self.counts.days.items()
        }
        for i in range(200):
            self.news.jobs[i] = {
                "name": "é" * 80,
                "category": "sonarr-usenet",
                "status": "Failed",
                "fail_message": b.USENET_REJECTED,
            }
            self.news.admitted_at[i] = 1
            self.news.rejection_messages[i] = (
                b.NZB_DETAILS["nzb_no_supported_video"]["opaque_or_ambiguous"]
                + " (Flodni HTTP 422, nzb_no_supported_video, opaque_or_ambiguous)"
            )
        snapshot = self.read()
        for row in snapshot["jobs"]:
            self.assertEqual(row["age_seconds"], snapshot["status"]["sampled_at"] - 1)
        admission = snapshot["usenet_admission"]
        self.assertEqual(
            admission["counts"], dict.fromkeys(b.ADMISSION_EVENTS, largest)
        )
        self.assertEqual(admission["probe_p99_ms"], largest)
        # Even 66 groups (three applications including unknown, ten
        # torrent and twelve Usenet combinations) at maximum field
        # widths fit alongside 200 titles and all 120 daily records.
        largest_group = {
            "app": "unknown",
            "protocol": "torrent",
            "stage": "in_progress",
            "reason": "interrupted",
            "outcome": "unavailable",
            "count": largest,
        }
        snapshot["status"]["groups"] = [largest_group] * 66
        self.assertLessEqual(
            len(json.dumps(snapshot, ensure_ascii=False).encode()), 256 << 10
        )
        # Exercise the actual listener and cache projection with every optional
        # section enabled and a full page of history evidence per loaded job.
        self.news.jobs.clear()
        self.news.admitted_at.clear()
        self.store.readiness = mounted = b.MountedObserver(self.store)
        mounted.pending = b.MOUNTED_CAPACITY
        # Keep follow-ups within eligible results and reasons within unavailable.
        unit = largest // 100
        for phase, n in (("first", unit * 15), ("followup", unit * 6)):
            for outcome in b.MOUNTED_OUTCOMES:
                mounted.counts[phase + "_" + outcome] = n
            mounted.counts[phase + "_attempts"] = n * 5 + unit
        mounted.counts.update(refused=largest, followup_skipped=unit)
        mounted.details.update(dict.fromkeys(mounted.details, unit))
        b.Bridge.history = observer = b.ClientHistoryObserver(None, None)
        self.addCleanup(observer.close)
        evidence = {"targets": 125, "imported": 100, "failed": 0, "ignored": 25}
        for i in range(200):
            job = {
                "category": "sonarr-cloud",
                "state": "stoppedUP",
                "hash": f"{i:040x}",
                "name": "é" * 80,
                "added_on": 1,
            }
            self.store.torrents[job["hash"]] = job
            observer._cache[id(job)] = (
                job,
                time.monotonic(),
                {"outcome": "partial", "import_evidence": evidence},
            )
        packs = self.read()
        self.assertEqual(len(packs["jobs"]), 200)
        for row in packs["jobs"]:
            self.assertEqual(row["title"], "é" * 80)
            self.assertEqual(row["age_seconds"], packs["status"]["sampled_at"] - 1)
            self.assertEqual(row["import_evidence"], evidence)
        self.assertEqual(packs["history"], snapshot["history"])
        self.assertEqual(len(snapshot["submissions"]["rows"]), 120)
        self.assertEqual(packs["submissions"], snapshot["submissions"])
        self.assertEqual(packs["usenet_admission"], admission)
        self.assertIn("usenet_activity", packs)
        self.assertEqual(packs["mounted_activity"], mounted.snapshot_locked())
        self.assertEqual(packs["mounted_details"], mounted.details)
        # Pad the real groups to the conservative upper bound above.
        packs["status"]["groups"] = [largest_group] * 66
        self.assertLessEqual(
            len(json.dumps(packs, ensure_ascii=False).encode()), 256 << 10
        )
        # Pad even combinations that cannot occur together. Include all
        # submission cohorts, full stage times and a marker on every row.
        for row in packs["jobs"]:
            row["timing_ms"] = dict.fromkeys(
                ("admission", "staging", "confirmation"), largest
            )
            row["queue_reason"] = "import_pending"
        encoded = json.dumps(packs, ensure_ascii=False, separators=(",", ":")).encode()
        for row in packs["jobs"]:
            row["attempt"] = "ab" * 16
        marked = json.dumps(packs, ensure_ascii=False, separators=(",", ":")).encode()
        self.assertEqual(len(marked) - len(encoded), 45 * 200)
        # Keep the two unused bytes of the original 47-byte allowance.
        self.assertLessEqual(len(marked) + 2 * 200, 256 << 10)
        self.assertEqual(len(snapshot["jobs"]), 200)
        self.assertEqual(
            snapshot["jobs"][0]["detail"], "nzb_no_supported_video.opaque_or_ambiguous"
        )
        rows = snapshot["history"]["rows"]
        self.assertEqual(len(rows), 120)
        self.assertEqual(len({(r["day"], r["app"], r["protocol"]) for r in rows}), 120)
        for row in rows:
            expected = b.SUBMISSIONS | b.CLIENT_EVENTS
            expected |= (
                {"failed"} if row["protocol"] == "torrent" else {"rejected", "held"}
            )
            self.assertEqual(row["counts"], dict.fromkeys(expected, largest))

    def test_cached_season_pack_is_one_current_job_and_never_a_final_check(self):
        bridge = self.bridge
        counts = self.counts
        job = {
            "category": "sonarr-cloud",
            "state": "stoppedUP",
            "hash": "a" * 40,
            "name": "<private>",
        }
        self.store.torrents.update({"pack": job, "new": dict(job)})
        observer = bridge.ClientHistoryObserver(
            lambda offset, limit: [job], bridge.count_client_history
        )
        self.addCleanup(observer.close)
        bridge.Bridge.history = observer
        with patch.object(
            bridge,
            "client_history",
            return_value=bridge._history_result("imported", grabbed=3, imported=3),
        ):
            self.assertTrue(observer._batch())
            observer._poll()
        with (
            patch.object(bridge.HTTP, "open", side_effect=AssertionError) as http,
            patch.object(
                bridge, "client_history", side_effect=AssertionError
            ) as lookup,
        ):
            for _ in range(2):
                snapshot = self.read()
                status = snapshot["status"]
                self.assertTrue(status["history_checks"])
                self.assertCountEqual(
                    [(group["outcome"], group["count"]) for group in status["groups"]],
                    [("imported", 1), ("unknown", 1)],
                )
                self.assertEqual(snapshot["history"]["rows"], [])
                self.assertNotIn("<private>", json.dumps(snapshot))
                self.assertNotIn(job["hash"], json.dumps(snapshot))
                self.assertEqual(counts.days, {})
            with patch.object(observer, "_max_age", 0):
                groups = self.read()["status"]["groups"]
                self.assertEqual(len(groups), 1)
                self.assertEqual(
                    (groups[0]["outcome"], groups[0]["count"]), ("unknown", 2)
                )
            http.assert_not_called()
            lookup.assert_not_called()

    def test_only_staged_jobs_use_allowlisted_outcomes(self):
        bridge = self.bridge
        states = ("Completed", "Queued", "Paused", "Failed")
        for i, state in enumerate(states):
            self.news.jobs[i] = {"category": "radarr-usenet", "status": state}
        with (
            patch.object(bridge.Bridge, "history") as history,
        ):
            for value in (*bridge.CLIENT_OUTCOMES, "<private>"):
                history.observation.return_value = {"outcome": value}
                snapshot = self.read()
                history.observation.assert_called_once_with(
                    self.news.jobs[0], evict=False
                )
                history.observation.reset_mock()
                expected = value if value in bridge.CLIENT_OUTCOMES else "unknown"
                for group in snapshot["status"]["groups"]:
                    self.assertEqual(
                        group["outcome"],
                        expected if group["stage"] == "staged" else "unknown",
                    )
                self.assertNotIn("<private>", json.dumps(snapshot))
