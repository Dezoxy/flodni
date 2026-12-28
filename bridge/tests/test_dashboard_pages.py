"""One private snapshot across bounded, authenticated import pages."""

import json
import time
from concurrent.futures import ThreadPoolExecutor
from unittest.mock import patch

from test_dashboard_api import DashboardFixture

PATH = "/api/dashboard/v1/imports"
PAGE = "X-Flodni-Page"
BATCH = "X-Flodni-Batch"


class ImportPageChecks(DashboardFixture):
    def fill(self):
        for i in range(400):
            self.store.torrents[i] = {
                "category": "sonarr-cloud",
                "name": "Same title",
                "state": "metaDL",
            }
        self.news.jobs["private"] = {
            "category": "radarr-usenet",
            "name": "Last film",
            "status": "Queued",
        }
        self.news.jobs["hidden"] = {
            "category": "radarr-usenet",
            "name": "private/path",
            "status": "Queued",
        }

    def page(self, number=0, batch=None, code=200):
        headers = [self.auth, (PAGE, str(number))]
        if batch is not None:
            headers.append((BATCH, batch))
        status, _, text = self.request(PATH, headers=headers)
        self.assertEqual(status, code)
        self.assertNotIn("private", text)
        self.assertLessEqual(len(text.encode()), 256 << 10)
        if code == 200:
            result = json.loads(text)
            self.assertEqual(result["schema"], 1)
            self.assertEqual(result["page"], number)
            self.assertRegex(result["batch"], r"^[0-9a-f]{32}$")
            if batch:
                self.assertEqual(result["batch"], batch)
            return result

    def test_pages_are_one_screened_snapshot(self):
        self.fill()
        with self.listener() as server:
            first = self.page()
            self.assertEqual(first["total_jobs"], 402)
            self.assertEqual(len(first["jobs"]), 200)
            self.assertEqual(sum(r["count"] for r in first["status"]["groups"]), 402)
            with self.store.lock:
                self.store.torrents.clear()
            with self.news.lock:
                self.news.jobs["private"]["name"] = "New name"
            self.assertEqual(self.read()["total_jobs"], 2)
            batch = first["batch"]
            self.page(2, batch, 409)
            second = self.page(1, batch)
            self.assertEqual(first["jobs"], second["jobs"])
            self.page(1, batch, 409)
            last = self.page(2, batch)
            self.assertEqual(
                [j["title"] for j in last["jobs"]], ["Hidden title", "Last film"]
            )
            self.assertIsNone(server.import_batch)
            self.page(2, batch, 409)
            self.assertEqual(self.page()["jobs"][-1]["title"], "New name")
            self.assertIsNone(server.import_batch)

    def test_new_reader_rotation_and_idle_expiry(self):
        self.fill()
        with self.listener() as server:
            old = self.page()["batch"]
            new = self.page()["batch"]
            self.assertNotEqual(old, new)
            self.page(1, old, 409)
            self.page(1, new)
            server.credentials.add("Same title")
            self.page(2, new, 409)
            self.assertEqual(self.page()["jobs"][0]["title"], "Hidden title")
            server.dashboard_token = b"R" * 32
            self.page(code=401)
            self.auth = ("Authorization", "Bearer " + "R" * 32)
            with patch.object(self.bridge, "IMPORT_BATCH_IDLE", 0.02):
                key = self.page()["batch"]
                until = time.monotonic() + 1
                while server.import_batch is not None and time.monotonic() < until:
                    time.sleep(0.01)
                self.assertIsNone(server.import_batch)
                self.page(1, key, 409)

    def test_pages_reject_invalid_requests_before_collection(self):
        with self.listener():
            self.assertEqual(self.request(PATH, headers=[])[0], 401)
            self.assertEqual(self.request(PATH, method="POST")[0], 405)
            self.assertEqual(self.request(PATH + "?q=private")[0], 404)
            self.assertEqual(
                self.request(PATH, headers=[self.auth, ("Origin", "null")])[0], 403
            )
            for extra in (
                [],
                [(PAGE, "00")],
                [(PAGE, "-1")],
                [(PAGE, "1000")],
                [(PAGE, "1")],
                [(PAGE, "0"), (PAGE, "0")],
                [(PAGE, "0"), (BATCH, "a" * 32)],
                [(PAGE, "1"), (BATCH, "private")],
                [(PAGE, "1"), (BATCH, "a" * 32), (BATCH, "b" * 32)],
            ):
                self.assertEqual(
                    self.request(PATH, headers=[self.auth, *extra])[0], 400
                )
            self.assertEqual(self.page()["jobs"], [])
            with self.store.lock:
                self.page(code=503)

    def test_limits_and_screening_outside_journal_locks(self):
        self.fill()
        screen = self.bridge.dashboard_title

        def checked(*args):
            self.assertFalse(self.store.lock.locked() or self.news.lock.locked())
            return screen(*args)

        with self.listener() as server:
            with patch.object(self.bridge, "dashboard_title", checked):
                self.page()
            with patch.object(self.bridge, "IMPORT_BATCH_BYTES", 100):
                self.page(code=503)
            self.assertIsNone(server.import_batch)
            with patch.object(self.bridge, "IMPORT_BATCH_JOBS", 401):
                self.page(code=503)
            self.assertIsNone(server.import_batch)

    def test_default_screening_remains_bounded(self):
        self.fill()
        with (
            self.listener(),
            patch.object(
                self.bridge, "dashboard_job", wraps=self.bridge.dashboard_job
            ) as screened,
        ):
            self.assertEqual(len(self.read()["jobs"]), 200)
            self.assertEqual(screened.call_count, 202)

    def test_rotation_during_capture_does_not_publish_stale_screen(self):
        self.fill()
        original = self.bridge.dashboard_job
        with self.listener() as server:

            def rotate(*args, **kwargs):
                row = original(*args, **kwargs)
                server.credentials.add("Same title")
                return row

            with patch.object(self.bridge, "dashboard_job", rotate):
                self.page(code=503)
            self.assertIsNone(server.import_batch)
            self.assertEqual(self.page()["jobs"][0]["title"], "Hidden title")

    def test_interleaved_summary_and_replacement(self):
        self.fill()
        with self.listener(), ThreadPoolExecutor(max_workers=2) as pool:
            prior = self.page()["batch"]
            for _ in range(3):
                summary = pool.submit(self.read)
                current = pool.submit(self.page).result()["batch"]
                self.assertEqual(len(summary.result()["jobs"]), 200)
                self.page(1, prior, 409)
                self.page(1, current)
                prior = current
            self.assertEqual(len(self.page(2, prior)["jobs"]), 2)
