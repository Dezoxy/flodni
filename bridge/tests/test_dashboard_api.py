"""Private dashboard API using synthetic journals and loopback requests."""

import contextlib
import http.client
import json
import os
import time
from pathlib import Path
from unittest.mock import patch

from test_bridge import BRIDGE_DIR, LocalBridgeTest
from test_status_page import basic, free_port

PATH = "/api/dashboard/v1"


class DashboardChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.store = self.bridge.Store(self.root / "torrents.json")
        self.news = self.bridge.Usenet("a" * 32)
        self.port = free_port()
        os.environ.update(BRIDGE_UI_PORT=str(self.port), BRIDGE_DASHBOARD_API="1")
        self.viewer = "viewer-" + "v" * 32
        self.password = "download-" + "d" * 32
        (self.root / "bridge-ui-password").write_text(self.viewer)
        self.secret = self.root / "bridge-dashboard-token"
        self.token = "T" * 31 + "!"
        self.secret.write_text(self.token + "\n")
        self.auth = ("Authorization", "Bearer " + self.token)

    def listener(self):
        return self.bridge.status_listener(self.store, self.news, self.password)

    def request(self, path=PATH, *, method="GET", headers=None, port=None):
        with contextlib.closing(
            http.client.HTTPConnection("127.0.0.1", port or self.port, timeout=3)
        ) as conn:
            conn.putrequest(method, path)
            for name, value in [self.auth] if headers is None else headers:
                conn.putheader(name, value)
            conn.endheaders()
            with conn.getresponse() as response:
                if not port:
                    self.assertEqual(response.headers["Cache-Control"], "no-store")
                    self.assertNotIn("Set-Cookie", response.headers)
                    self.assertNotIn("Access-Control-Allow-Origin", response.headers)
                return response.status, response.headers, response.read().decode()

    def read(self):
        status, headers, body = self.request()
        self.assertEqual(status, 200)
        self.assertEqual(headers.get_content_type(), "application/json")
        return json.loads(body)

    def test_opt_in_and_startup_validation(self):
        self.secret.unlink()
        del os.environ["BRIDGE_DASHBOARD_API"]
        with self.listener():
            self.assertEqual(self.request()[0], 404)
        os.environ["BRIDGE_DASHBOARD_API"] = "1"

        def refused():
            with (
                self.assertRaisesRegex(SystemExit, "configuration unavailable"),
                self.listener(),
            ):
                self.fail("invalid dashboard configuration accepted")

        refused()
        for value in (
            "",
            "x" * 31,
            "x" * 32 + " ",
            " " + self.token,
            self.token + "\nsecond",
            self.token + "\t",
            self.token + "ö",
            self.token + "\x7f",
            self.password,
            self.viewer,
            basic("viewer:" + self.viewer).split()[1],
            self.news.key,
            "x" * 4097,
        ):
            self.secret.write_text(value)
            refused()
        self.secret.write_text(self.token)
        for name in (
            "cloud-bridge-usenet-key",
            "radarr-key",
            "sonarr-key",
            "flodni-token",
        ):
            with self.subTest(name=name):
                other = self.root / name
                other.write_text(self.token + "\n")
                refused()
                other.write_text("different")
        with patch.dict(os.environ, BRIDGE_DASHBOARD_API="yes"):
            refused()
        del os.environ["BRIDGE_UI_PORT"]
        refused()

    def test_target_method_and_authentication_are_exclusive(self):
        viewer = ("Authorization", basic("viewer:" + self.viewer))
        api = self.serve(self.bridge.Bridge)
        port = int(api.rsplit(":", 1)[1])
        with self.listener():
            for credentials in (
                [],
                [viewer],
                [("Cookie", "SID=private")],
                [("Authorization", "Bearer " + self.viewer)],
                [("Authorization", "Bearer " + self.password)],
                [self.auth, self.auth],
                [viewer, self.auth],
                [("Authorization", "Bearer  " + self.token)],
            ):
                status, headers, body = self.request(headers=credentials)
                self.assertEqual((status, body), (401, "Authentication required"))
                self.assertIn("Bearer", headers["WWW-Authenticate"])
            for header in (
                ("Origin", "https://foreign.invalid"),
                ("Sec-Fetch-Site", "cross-site"),
            ):
                self.assertEqual(self.request(headers=[self.auth, header])[0], 403)
            for target in (PATH + "?", PATH + "?key=private", PATH + "/", "/" + PATH):
                self.assertEqual(self.request(target)[0], 404)
            for method in ("HEAD", "POST", "PUT", "DELETE", "OPTIONS"):
                status, headers, _ = self.request(method=method)
                self.assertEqual((status, headers["Allow"]), (405, "GET"))
            self.assertEqual(self.request("/")[0], 401)
            self.assertEqual(self.request(port=port)[0], 404)
            self.assertEqual(self.request("/api/v2/torrents/info", port=port)[0], 403)
            self.assertFalse(self.bridge.Bridge.sessions)
        self.bridge.log.assert_not_called()

    def test_fixed_schema_uses_only_cached_evidence_and_keeps_viewer_aggregate(self):
        b = self.bridge
        version = (BRIDGE_DIR / "VERSION").read_text().strip()
        job = self.store.new_job("f" * 40, "Épisode.S01E02", "sonarr-cloud")
        job.update(state="stoppedUP", message="raw-error", content_path="/private/dir")
        self.store.torrents[job["hash"]] = job
        self.news.jobs["u"] = {
            "name": "Film (2025)",
            "category": "radarr-usenet",
            "status": "Paused",
            "fail_message": b.USENET_TEMPORARY,
            "digest": "f" * 64,
            "nzo_id": "private-id",
        }
        history = b.ClientHistoryObserver(None, None)
        history._cache[id(job)] = (job, time.monotonic(), "imported")
        b.Bridge.history = history
        with (
            self.listener(),
            patch.object(Path, "read_text", side_effect=AssertionError),
            patch.object(b, "request", side_effect=AssertionError) as upstream,
            patch.object(b, "client_history", side_effect=AssertionError) as client,
            patch.object(b, "count", side_effect=AssertionError) as count,
            patch.object(b, "save_journal", side_effect=AssertionError) as save,
        ):
            with (
                patch.object(b.time, "time", return_value=1800000000.75),
                patch.object(history, "outcome", wraps=history.outcome) as lookup,
            ):
                snapshot = self.read()
                lookup.assert_called_once_with(job, evict=False)
            self.assertEqual(
                snapshot,
                {
                    "version": version,
                    "total_jobs": 2,
                    "truncated": False,
                    "status": {
                        "sampled_at": 1800000000,
                        "usenet": "enabled",
                        "history_checks": True,
                        "groups": [
                            {
                                "app": "radarr",
                                "protocol": "usenet",
                                "stage": "on_hold",
                                "reason": "temporary",
                                "outcome": "unknown",
                                "count": 1,
                            },
                            {
                                "app": "sonarr",
                                "protocol": "torrent",
                                "stage": "staged",
                                "reason": "none",
                                "outcome": "imported",
                                "count": 1,
                            },
                        ],
                    },
                    "jobs": [
                        {
                            "app": "sonarr",
                            "protocol": "torrent",
                            "title": "Épisode S01E02",
                            "stage": "staged",
                            "outcome": "imported",
                            "reason": "none",
                            "detail": "",
                        },
                        {
                            "app": "radarr",
                            "protocol": "usenet",
                            "title": "Film (2025)",
                            "stage": "on_hold",
                            "outcome": "unknown",
                            "reason": "temporary",
                            "detail": "",
                        },
                    ],
                },
            )
            history._cache[id(job)] = (job, time.monotonic() - 301, "imported")
            expired = self.read()
            self.assertEqual(expired["jobs"][0]["outcome"], "unknown")
            self.assertEqual(expired["status"]["groups"][1]["outcome"], "unknown")
            self.assertIn(id(job), history._cache)
            history._cache[id(job)] = (job, time.monotonic(), "raw-error")
            self.assertEqual(self.read()["jobs"][0]["outcome"], "unknown")
            page = self.request(
                "/", headers=[("Authorization", basic("viewer:" + self.viewer))]
            )
            self.assertEqual(page[0], 200)
            self.assertNotIn("Épisode", page[2])
            self.assertNotIn("Film", page[2])
            for mock in (upstream, client, count, save):
                mock.assert_not_called()

    def test_unsafe_names_and_unrecognized_values_stay_private(self):
        unsafe = (
            "https://tracker.example.invalid/key",
            "/private/folder",
            r"C:\private",
            "magnet:?xt=private",
            "Film\nHeader",
            "Film\u202e",
            "<script>",
            "Film.10.1.2.3",
            "2001:db8::1",
            "f" * 40,
            "show-" + "a" * 32,
            "Film.token=private",
            "Film_password_sensitive",
            self.token,
            self.viewer,
            "A" * 5000,
            None,
        )
        for index, name in enumerate(unsafe):
            self.store.torrents[index] = {
                "category": "radarr-cloud",
                "name": name,
                "state": "raw-state",
                "message": "raw-error",
            }
        with self.listener():
            jobs = self.read()["jobs"]
            self.assertEqual(len(jobs), len(unsafe))
            for job in jobs:
                self.assertEqual(job["title"], "Hidden title")
                self.assertEqual(job["stage"], "unknown")
                self.assertEqual(job["reason"], "unknown")
                self.assertEqual(job["detail"], "")

    def test_display_names_hide_uuids_and_known_job_fragments(self):
        uid = "abcdefab1234deadbeefabcdefabcdef"
        digest = "dabc" * 16
        info_hash = "efab" * 10
        torrent = self.store.new_job(info_hash, "", "sonarr-cloud")
        self.store.torrents[info_hash] = torrent
        news = {
            "category": "sonarr-usenet",
            "status": "Queued",
            "nzo_id": uid,
            "digest": digest,
        }
        self.news.jobs[uid] = news
        with self.listener():
            for row, index, fragment in (
                (torrent, 0, info_hash[:8].upper()),
                (news, 1, uid[:12].upper()),
                (news, 1, uid[-8:]),
                (news, 1, digest[:8]),
                (news, 1, "abcdefab-1234-dead-beef-abcdefabcdef"),
                (torrent, 0, "abcd1234-dead-beef-abcd-deadbeefabcd"),
            ):
                with self.subTest(index=index, fragment=fragment):
                    row["name"] = f"Episode.S01E02.[{fragment}]"
                    self.assertEqual(
                        self.read()["jobs"][index]["title"], "Hidden title"
                    )
            torrent["name"] = news["name"] = "Épisode.S01E02E03E04.1080p"
            self.assertEqual(
                [job["title"] for job in self.read()["jobs"]],
                ["Épisode S01E02E03E04 1080p"] * 2,
            )

    def test_rejections_require_exact_fixed_messages_and_matching_parent(self):
        b = self.bridge
        row = {
            "name": "Test",
            "category": "sonarr-usenet",
            "status": "Failed",
            "fail_message": b.USENET_REJECTED,
        }
        self.news.jobs["u"] = row
        explanation = b.NZB_DETAILS["archive_header"]["checksum"]
        message = explanation + " (Flodni HTTP 422, archive_header, checksum)"
        with self.listener():
            for raw, expected in (
                ("", ""),
                (message, "archive_header.checksum"),
                (message.replace("archive_header", "nzb_no_supported_video"), ""),
                (message.replace("422", "400"), ""),
                ("private " + message, ""),
                (
                    b.NZB_REJECTIONS[422][1]["article_missing"]
                    + " (Flodni HTTP 422, article_missing)",
                    "article_missing",
                ),
            ):
                self.news.rejection_messages["u"] = raw
                job = self.read()["jobs"][0]
                self.assertEqual(
                    (job["stage"], job["reason"], job["detail"]),
                    ("failed", "rejected", expected),
                )
            self.news.rejection_messages["u"] = message
            for status, error, stage, reason in (
                ("Queued", "", "in_progress", "none"),
                ("Completed", "", "staged", "none"),
                ("Paused", b.USENET_INTERRUPTED, "on_hold", "interrupted"),
                ("Paused", "private", "on_hold", "unknown"),
                ("Failed", "private", "failed", "unknown"),
            ):
                row.update(status=status, fail_message=error)
                job = self.read()["jobs"][0]
                self.assertEqual(
                    (job["stage"], job["reason"], job["detail"]), (stage, reason, "")
                )

    def test_limit_balances_protocols_and_busy_journals_return_no_data(self):
        with self.listener():
            self.assertEqual(self.read()["jobs"], [])
            for i in range(200):
                self.store.torrents[i] = {
                    "name": "Test",
                    "category": "sonarr-cloud",
                    "state": "metaDL",
                }
            self.assertFalse(self.read()["truncated"])
            self.news.jobs[0] = {
                "name": "Film",
                "category": "radarr-usenet",
                "status": "Queued",
            }
            snapshot = self.read()
            self.assertEqual(len(snapshot["jobs"]), 200)
            self.assertEqual(snapshot["total_jobs"], 201)
            self.assertTrue(snapshot["truncated"])
            self.assertEqual(snapshot["jobs"][-1]["protocol"], "usenet")
            for lock in (self.store.lock, self.news.lock):
                with lock:
                    status, _, body = self.request()
                    self.assertEqual((status, body), (503, "Status unavailable"))

    def test_status_flags_without_a_usenet_backend(self):
        self.news = None
        with self.listener():
            for enabled, expected in (("0", "disabled"), ("1", "unavailable")):
                with patch.dict(os.environ, FLODNI_USENET_ENABLED=enabled):
                    status = self.read()["status"]
                    self.assertEqual(status["usenet"], expected)
                    self.assertIs(status["history_checks"], False)
                    self.assertEqual(status["groups"], [])

    def test_status_counts_the_complete_journals_without_exporting_older_rows(self):
        b = self.bridge
        private = "private-marker"
        self.store.torrents["old"] = {"category": private, "state": private}
        held = {
            "category": "sonarr-cloud",
            "state": "stoppedDL",
            "name": "Test",
            "message": private,
        }
        self.store.torrents["old-hold"] = held.copy()
        for i in range(200):
            self.store.torrents[i] = {"category": "radarr-cloud", "state": "checkingDL"}
            self.news.jobs[i] = {
                "category": "radarr-usenet",
                "status": "Failed",
                "fail_message": b.USENET_REJECTED,
            }
        self.store.torrents["new-hold"] = held
        for i, message in enumerate(
            (b.USENET_INTERRUPTED, b.USENET_TEMPORARY, private)
        ):
            self.news.jobs[200 + i] = {
                "category": "sonarr-usenet",
                "status": "Paused",
                "fail_message": message,
            }
        with self.listener():
            snapshot = self.read()
        self.assertNotIn(private, json.dumps(snapshot))
        self.assertEqual(len(snapshot["jobs"]), 200)
        self.assertTrue(snapshot["truncated"])
        self.assertEqual(snapshot["total_jobs"], 406)
        self.assertEqual(
            snapshot["jobs"][0],
            {
                "app": "sonarr",
                "protocol": "torrent",
                "stage": "unknown",
                "reason": "unknown",
                "outcome": "unknown",
                "title": "Test",
                "detail": "",
                "readiness_hold": True,
            },
        )
        self.assertTrue(
            all("readiness_hold" not in job for job in snapshot["jobs"][1:])
        )
        groups = snapshot["status"]["groups"]
        self.assertEqual(sum(row["count"] for row in groups), snapshot["total_jobs"])
        self.assertCountEqual(
            [
                (
                    row["app"],
                    row["protocol"],
                    row["stage"],
                    row["reason"],
                    row["outcome"],
                    row["count"],
                )
                for row in groups
            ],
            [
                ("unknown", "torrent", "unknown", "none", "unknown", 1),
                ("sonarr", "torrent", "on_hold", "readiness", "unknown", 2),
                ("radarr", "torrent", "in_progress", "none", "unknown", 200),
                ("radarr", "usenet", "failed", "none", "unknown", 200),
                ("sonarr", "usenet", "on_hold", "interrupted", "unknown", 1),
                ("sonarr", "usenet", "on_hold", "temporary", "unknown", 1),
                ("sonarr", "usenet", "on_hold", "unknown", "unknown", 1),
            ],
        )
