"""Optional, transient queue observations from synthetic Sonarr and Radarr pages."""

import json
import urllib.error
from http.server import BaseHTTPRequestHandler
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_client_history import (
    GRAB,
    IMPORT,
    NZB,
    OBSERVED,
    START,
    TORRENT,
    page,
    row,
    staged_nzb,
    staged_torrent,
)


def entry(target=1, **fields):
    return {
        "id": 100 + target,
        "downloadId": NZB,
        "episodeId": target,
        "added": row(1, GRAB)["date"],
        "status": "completed",
        "trackedDownloadState": "importBlocked",
        "statusMessages": ["private"],
        "outputPath": "/private",
        "title": "private",
        **fields,
    }


class ClientQueueChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.b = self.bridge
        for app in ("sonarr", "radarr"):
            (self.root / (app + "-key")).write_text("synthetic")
        self.job = dict(staged_nzb(), nzo_id=NZB, name="Fixture")
        self.news = self.b.Bridge.usenet = self.b.Usenet("synthetic")
        self.news.jobs[NZB] = self.job
        self.news.admitted_at[NZB] = START
        self.clock = self.enterContext(patch.object(self.b, "time"))
        self.clock.time.return_value = OBSERVED
        self.clock.monotonic.return_value = 10
        self.get_json = self.b._history_json
        self.send = self.enterContext(patch.object(self.b, "_history_json"))

    def observe(self, history, queue, *, enabled=True, job=None):
        job = job or self.job
        self.send.reset_mock()
        self.send.side_effect = [history, queue]
        observer = self.b.ClientHistoryObserver(
            lambda offset, limit: [job], None, queue_checks=enabled
        )
        self.assertTrue(observer._batch())
        observer._poll()
        return observer

    def test_exact_episode_set_shares_one_current_grab_and_expires_before_history(self):
        history = page(row(1, GRAB, 1), row(2, GRAB, 2, 2))
        queue = page(entry(2), entry())
        observer = self.observe(history, queue)
        self.assertEqual(self.send.call_count, 2)
        req, timeout = self.send.call_args.args
        self.assertEqual(
            req.full_url, self.b.APPS["sonarr"] + "/api/v3/queue?page=1&pageSize=250"
        )
        self.assertEqual(req.get_method(), "GET")
        self.assertEqual(req.get_header("X-api-key"), "synthetic")
        self.assertLessEqual(timeout, 2)
        result = observer.observation(self.job)
        self.assertEqual(result["queue_reason"], "import_blocked")
        self.assertEqual(result["outcome"], "unknown")
        self.assertEqual(result["import_evidence"]["targets"], 2)
        self.assertNotIn("private", repr(result))
        group = self.b.dashboard_group(self.job, False, result)
        projected = self.b.dashboard_job(self.job, group, "", (), cached=result)
        self.assertEqual(projected["queue_reason"], "import_blocked")
        self.assertNotIn(NZB, repr(projected))
        self.assertNotIn("private", repr(projected))
        for bad in ("private", ["import_pending"], True):
            invalid = dict(result, queue_reason=bad)
            self.assertNotIn(
                "queue_reason",
                self.b.dashboard_job(self.job, group, "", (), cached=invalid),
            )
        self.assertEqual(observer.observation(dict(self.job)), {"outcome": "unknown"})
        self.clock.monotonic.return_value += 60
        self.assertEqual(
            observer.observation(self.job),
            {k: v for k, v in result.items() if k != "queue_reason"},
        )

    def test_movie_requires_current_attempt_even_with_reused_hash(self):
        job = dict(staged_torrent(), completion_on=START + 1)
        grab = row(1, GRAB, movieId=4, downloadId=TORRENT)
        movie = entry(
            movieId=4, downloadId=TORRENT.upper(), trackedDownloadState="importPending"
        )
        del movie["episodeId"]
        observer = self.observe(page(grab), page(movie), job=job)
        self.assertEqual(observer.observation(job)["queue_reason"], "import_pending")
        self.assertIn(
            self.b.APPS["radarr"] + "/api/v3/queue?",
            self.send.call_args.args[0].full_url,
        )
        prior = dict(grab, id=3, date="2023-12-31T23:59:59Z")
        for history, queued in (
            (page(grab), dict(movie, movieId=5)),
            (page(grab), dict(movie, movieId=True)),
            (page(grab), dict(movie, added=prior["date"])),
            (page(grab), dict(movie, added="2024-01-01T00:00:01.100Z")),
            (page(grab), dict(movie, added="2024-01-01T00:00:01.000Z")),
            (page(grab, prior), movie),
            (page(grab, dict(grab, id=2)), movie),
            (page(grab), dict(movie, downloadId="a" * 40)),
        ):
            with self.subTest(history=len(history["records"])):
                observer = self.observe(history, page(queued), job=job)
                self.assertNotIn("queue_reason", observer.observation(job))
        job.pop("completion_on")
        self.assertNotIn(
            "queue_reason",
            self.observe(page(grab), page(movie), job=job).observation(job),
        )

    def test_pending_releases_do_not_mask_matching_sonarr_and_radarr_jobs(self):
        movie = entry(
            movieId=4, downloadId=TORRENT, trackedDownloadState="importPending"
        )
        del movie["episodeId"]
        for job, history, tracked, target, reason in (
            (
                self.job,
                page(row(1, GRAB), row(2, GRAB, 2)),
                [entry(), entry(2)],
                "episodeId",
                "import_blocked",
            ),
            (
                dict(staged_torrent(), completion_on=START + 1),
                page(row(1, GRAB, movieId=4, downloadId=TORRENT)),
                [movie],
                "movieId",
                "import_pending",
            ),
        ):
            for status in ("delay", "downloadClientUnavailable", "fallback"):
                pending = {"id": 203, "status": status, target: 9, "title": "private"}
                nullable = dict(
                    pending,
                    id=204,
                    downloadId=None,
                    trackedDownloadState=None,
                    trackedDownloadStatus=None,
                )
                with self.subTest(target=target, status=status):
                    queue = page(pending, *tracked, nullable)
                    result = self.observe(history, queue, job=job).observation(job)
                    self.assertEqual(result.get("queue_reason"), reason)
                    self.assertEqual(result["outcome"], "unknown")
                    self.assertNotIn("private", repr(result))
            for bad in (
                dict(pending, id=101),
                dict(pending, id=True),
                dict(pending, id=0),
                dict(pending, trackedDownloadState="importBlocked"),
                dict(pending, trackedDownloadStatus="warning"),
                dict(pending, trackedDownloadState=False),
                dict(pending, status="completed"),
                dict(pending, status=["delay"]),
                dict(pending, downloadId=""),
                dict(pending, downloadId=False),
                dict(pending, downloadId="a" * 32),
                dict(pending, downloadId=tracked[0]["downloadId"]),
            ):
                with self.subTest(target=target, bad=bad):
                    queue = page(*tracked, bad)
                    result = self.observe(history, queue, job=job).observation(job)
                    self.assertNotIn("queue_reason", result)
                    self.assertIn("import_evidence", result)
            for queue in (
                page(pending, *tracked[:-1]),
                page(pending, *tracked, dict(tracked[0], id=201)),
                page(
                    pending,
                    dict(tracked[0], added=row(1, GRAB, second=0)["date"]),
                    *tracked[1:],
                ),
                dict(page(pending, *tracked), totalRecords=5),
            ):
                self.assertNotIn(
                    "queue_reason",
                    self.observe(history, queue, job=job).observation(job),
                )

    def test_torrent_grab_in_admission_second_cannot_supply_a_queue_reason(self):
        job = dict(staged_torrent(), completion_on=START)
        grab = row(1, GRAB, second=0, movieId=4, downloadId=TORRENT)
        movie = entry(movieId=4, downloadId=TORRENT, added=grab["date"])
        del movie["episodeId"]
        result = self.observe(page(grab), page(movie), job=job).observation(job)
        self.assertNotIn("queue_reason", result)
        self.send.assert_called_once()

    def test_unmatched_truncated_mixed_or_malformed_pages_leave_history_intact(self):
        history = page(row(1, GRAB), row(2, GRAB, 2, 2))
        baseline = self.observe(history, None, enabled=False).observation(self.job)
        self.assertEqual(self.send.call_count, 1)
        for data in (
            page(),
            page(entry()),
            page(entry(), entry()),
            page(entry(), entry(2), entry(3)),
            page(entry(), entry(2, trackedDownloadState="importPending")),
            page(entry(), entry(2, status="downloading")),
            page(entry(), entry(2, trackedDownloadState=["importBlocked"])),
            page(entry(), entry(2, trackedDownloadState="imported")),
            page(entry(), entry(2, added=None)),
            page(entry(), entry(2, added=row(2, GRAB, second=2)["date"])),
            page(entry(), entry(2, episodeId=None)),
            page(entry(), entry(2, downloadId=None)),
            page(entry(), entry(2, episodeId=True)),
            page(entry(), entry(2, episodeId=2.0)),
            page(entry(), entry(2, episodeIds=[2, 3])),
            page(entry(), entry(2, movieId=4)),
            page(entry(), entry(2, id=101)),
            page(entry(), entry(2, id=None)),
            page(entry(), entry(2, id=-1)),
            page(entry(), entry(2, id=True)),
            dict(page(entry(), entry(2)), totalRecords=3),
            dict(page(entry(), entry(2)), pageSize=251),
            dict(page(entry(), entry(2)), page=True),
            page(entry(), None),
            None,
            TimeoutError("private"),
            ValueError("private"),
            urllib.error.HTTPError("url", 401, "private", {}, None),
        ):
            with self.subTest(kind=type(data).__name__):
                self.assertEqual(
                    self.observe(history, data).observation(self.job), baseline
                )
                self.assertEqual(self.send.call_count, 2)
        self.b.log.assert_not_called()

    def test_missing_admission_and_old_or_conclusive_history_skip_queue(self):
        for history in (
            page(),
            page(row(1, GRAB), row(2, IMPORT)),
            page(row(1, GRAB), row(2, GRAB)),
            page(row(1, GRAB, second=11)),
            dict(page(row(1, GRAB)), totalRecords=2),
        ):
            self.observe(history, page(entry()))
            self.assertEqual(self.send.call_count, 1)
        for admission in (START + 2, None):
            self.news.admitted_at[NZB] = admission
            self.observe(page(row(1, GRAB)), page(entry()))
            self.assertEqual(self.send.call_count, 1)
        self.news.admitted_at[NZB] = START
        self.news.jobs[NZB] = dict(self.job)
        self.observe(page(row(1, GRAB)), page(entry()))
        self.assertEqual(self.send.call_count, 1)

    def test_final_removal_and_cancellation_never_queue_or_reuse_live_evidence(self):
        observer = self.b.ClientHistoryObserver(
            lambda *args: [self.job], lambda *args, **kw: None, queue_checks=True
        )
        self.send.return_value = page(row(1, GRAB))
        observer._finish(self.job, OBSERVED)
        self.send.assert_called_once()
        self.clock.monotonic.return_value += 6
        observer = self.b.ClientHistoryObserver(
            lambda *args: [self.job], None, queue_checks=True
        )

        def remove(req, timeout):
            self.assertFalse(observer._condition.locked())
            self.assertFalse(self.news.lock.locked())
            observer.removed(self.job)
            return page(row(1, GRAB))

        self.send.side_effect = remove
        observer._batch()
        observer._poll()
        self.assertEqual(self.send.call_count, 2)
        self.assertEqual(observer.observation(self.job), {"outcome": "unknown"})

    def test_real_bounded_client_page_no_redirects_or_raw_responses(self):
        requests = []
        history = json.dumps(page(row(1, GRAB))).encode()
        record = entry()
        queue = json.dumps(page(record)).encode()
        too_large = self.b.HISTORY_BODY_LIMIT + 1

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                path = self.path.split("?", 1)[0]
                requests.append((path, self.headers.get("X-Api-Key") == "synthetic"))
                if path == "/base/api/v3/history":
                    status, payload, length = 200, history, len(history)
                else:
                    status, payload, length = reply
                self.send_response(status)
                self.send_header("Location", "/do-not-follow")
                self.send_header("Content-Length", str(length))
                self.end_headers()
                self.wfile.write(payload)

        self.b.APPS["sonarr"] = self.serve(Handler) + "/base"
        self.send.side_effect = self.get_json
        collision = queue.replace(b'"page": 1', b'"page": 1, "page": 1')
        for reply, expected in (
            ((200, queue, len(queue)), "import_blocked"),
            ((200, b"", too_large), None),
            ((200, collision, len(collision)), None),
            ((302, b"", 0), None),
            ((403, b"", 0), None),
        ):
            requests.clear()
            observer = self.b.ClientHistoryObserver(
                lambda *args: [self.job], None, queue_checks=True
            )
            observer._batch()
            observer._poll()
            result = observer.observation(self.job)
            self.assertEqual(result.get("queue_reason"), expected)
            self.assertEqual(result["import_evidence"]["targets"], 1)
            self.assertNotIn("private", repr(result))
            self.assertEqual(
                requests, [("/base/api/v3/history", True), ("/base/api/v3/queue", True)]
            )
        self.b.log.assert_not_called()

    def test_inflight_queue_response_cannot_follow_a_removed_job(self):
        observer = self.b.ClientHistoryObserver(
            lambda *args: [self.job], None, queue_checks=True
        )

        def request(req, timeout):
            if "/history?" in req.full_url:
                return page(row(1, GRAB))
            self.assertFalse(observer._condition.locked())
            self.assertFalse(self.news.lock.locked())
            observer.removed(self.job)
            return page(entry())

        self.send.side_effect = request
        observer._batch()
        observer._poll()
        self.assertEqual(self.send.call_count, 2)
        self.assertEqual(observer.observation(self.job), {"outcome": "unknown"})
        self.assertEqual(observer.observation(dict(self.job)), {"outcome": "unknown"})
