"""Private dashboard API using synthetic journals and loopback requests."""

import base64
import contextlib
import http.client
import io
import json
import os
import socket
import threading
import time
from pathlib import Path
from unittest.mock import patch

from test_bridge import BRIDGE_DIR, LocalBridgeTest

PATH = "/api/dashboard/v1"


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


class DashboardFixture(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.store = self.bridge.Store(self.root / "torrents.json")
        self.news = self.bridge.Usenet("a" * 32)
        self.port = free_port()
        os.environ.update(BRIDGE_UI_PORT=str(self.port), BRIDGE_DASHBOARD_API="1")
        self.password = "download-" + "d" * 32
        (self.root / "cloud-bridge-password").write_text(self.password)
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
                    self.assertEqual(response.headers["Referrer-Policy"], "no-referrer")
                    self.assertEqual(
                        response.headers["X-Content-Type-Options"], "nosniff"
                    )
                    self.assertIn(
                        "default-src 'none'",
                        response.headers["Content-Security-Policy"],
                    )
                    self.assertIn(
                        "frame-ancestors 'none'",
                        response.headers["Content-Security-Policy"],
                    )
                    self.assertNotIn(
                        "unsafe-inline", response.headers["Content-Security-Policy"]
                    )
                    self.assertNotIn("Access-Control-Allow-Origin", response.headers)
                return response.status, response.headers, response.read().decode()

    def read(self):
        status, headers, body = self.request()
        self.assertEqual(status, 200)
        self.assertEqual(headers.get_content_type(), "application/json")
        return json.loads(body)


class DashboardChecks(DashboardFixture):
    def test_only_authenticated_status_reports_paused_journals(self):
        header = "X-Flodni-Paused-Journals"
        with self.listener():
            self.assertNotIn(header, self.request()[1])
            self.news.paused = True
            self.assertEqual(self.request()[1][header], "usenet")
            self.store.paused = True
            self.assertEqual(self.request()[1][header], "torrent, usenet")
            self.assertNotIn(header, self.request(headers=[])[1])
            self.assertNotIn(
                header, self.request(headers=[self.auth, ("Origin", "null")])[1]
            )

    def test_disabled_api_ignores_legacy_settings_and_does_not_listen(self):
        self.secret.unlink()
        del os.environ["BRIDGE_DASHBOARD_API"]
        with patch("builtins.print"):
            self.bridge.main(["--version"])
        with patch.object(self.bridge, "StatusServer") as constructor:
            with self.listener() as listener:
                self.assertIsNone(listener)
            os.environ.update(BRIDGE_DASHBOARD_API="0", BRIDGE_UI_BIND="invalid")
            with self.listener() as listener:
                self.assertIsNone(listener)
            constructor.assert_not_called()

    def test_retired_password_is_never_read(self):
        (self.root / "bridge-ui-password").mkdir()
        with self.listener() as listener:
            self.assertEqual(listener.server_address, ("127.0.0.1", self.port))
            self.assertEqual(self.read()["total_jobs"], 0)
        self.assertEqual(listener.socket.fileno(), -1)

    def test_opt_in_and_startup_validation(self):
        self.secret.unlink()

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

    def test_mounted_activity_is_optional_authenticated_and_numeric_only(self):
        with self.listener():
            self.assertNotIn("mounted_activity", self.read())
            with self.bridge.MountedObserver(self.store) as observer:
                self.store.readiness = observer
                status, _, text = self.request(headers=[])
                self.assertEqual(status, 401)
                self.assertNotIn("mounted_activity", text)
                self.assertNotIn("mounted_details", text)
                snapshot = self.read()
                got = snapshot["mounted_activity"]
                self.assertEqual(
                    snapshot["mounted_details"],
                    {
                        f"{phase}_{key}": 0
                        for phase in ("first", "followup")
                        for key in (
                            "playback_guard",
                            "missing_header",
                            "helper_failure",
                            "discarded",
                        )
                    },
                )
                expected = {
                    "pending": 0,
                    "delayed": 0,
                    "delay_seconds": 60,
                    "limit": 8,
                    "refused": 0,
                    "followup_skipped": 0,
                }
                for phase in ("first", "followup"):
                    for outcome in (
                        "attempts",
                        "sampled",
                        "busy",
                        "timeout",
                        "mismatch",
                        "unavailable",
                    ):
                        expected[f"{phase}_{outcome}"] = 0
                self.assertEqual(got, expected)
                self.assertTrue(all(type(v) is int for v in got.values()))
            self.assertNotIn("mounted_activity", self.read())

    def test_target_method_and_authentication_are_exclusive(self):
        viewer = (
            "Authorization",
            "Basic " + base64.b64encode(b"viewer:retired").decode(),
        )
        api = self.serve(self.bridge.Bridge)
        port = int(api.rsplit(":", 1)[1])
        output = io.StringIO()
        with (
            contextlib.redirect_stderr(output),
            patch.object(
                self.bridge, "dashboard_snapshot", side_effect=AssertionError
            ) as snapshot,
            patch.object(
                self.bridge, "dashboard_history", side_effect=AssertionError
            ) as history,
            self.listener(),
        ):
            for credentials in (
                [],
                [viewer],
                [("Cookie", "SID=private")],
                [("Authorization", "Bearer retired")],
                [("Authorization", "Bearer " + self.password)],
                [self.auth, self.auth],
                [viewer, self.auth],
                [("Authorization", "Bearer  " + self.token)],
            ):
                status, headers, body = self.request(headers=credentials)
                self.assertEqual((status, body), (401, "Authentication required"))
                self.assertEqual(headers["WWW-Authenticate"], "Bearer")
            for header in (
                ("Origin", "https://foreign.invalid"),
                ("Sec-Fetch-Site", "cross-site"),
            ):
                self.assertEqual(self.request(headers=[self.auth, header])[0], 403)
            for target in (PATH + "?", PATH + "?key=private", PATH + "/", "/" + PATH):
                self.assertEqual(self.request(target)[0], 404)
            for method in (
                "HEAD",
                "POST",
                "PUT",
                "DELETE",
                "OPTIONS",
                "PATCH",
                "PRIVATE",
            ):
                status, headers, body = self.request(method=method)
                self.assertEqual((status, headers["Allow"]), (405, "GET"))
                self.assertEqual(body, "" if method == "HEAD" else "Method not allowed")
            for path in (
                "/",
                "/?",
                "/?private",
                "//",
                "/status.html",
                "/health",
                "/api",
                "/api/v2/auth/login",
                "/api/v2/torrents/delete",
            ):
                for credentials in ([], [viewer], [self.auth]):
                    status, headers, body = self.request(path, headers=credentials)
                    self.assertEqual((status, body), (404, "Not found"))
                    self.assertNotIn("WWW-Authenticate", headers)
                    self.assertEqual(headers.get_content_type(), "text/plain")
            self.assertEqual(self.request(port=port)[0], 404)
            self.assertEqual(self.request("/api/v2/torrents/info", port=port)[0], 403)
            self.assertFalse(self.bridge.Bridge.sessions)
            snapshot.assert_not_called()
            history.assert_not_called()
        self.assertEqual(output.getvalue(), "")
        self.bridge.log.assert_not_called()

    def test_job_age_uses_only_valid_admission_times_and_preserves_zero(self):
        job = self.store.new_job("f" * 40, "Fixture", "sonarr-cloud")
        self.store.torrents[job["hash"]] = job
        self.news.jobs["u"] = {
            "name": "Fixture",
            "status": "Completed",
            "category": "sonarr-usenet",
            "added_on": 99,
        }
        with (
            self.listener(),
            patch.object(self.bridge.time, "time", return_value=100.25),
        ):
            # A field injected into a Usenet row cannot establish age.
            self.assertNotIn("age_seconds", self.read()["jobs"][1])
            for stamp, age in (
                (99, 1),
                (100, 0),
                (101, None),
                (0, None),
                (-1, None),
                (True, None),
                (1.5, None),
                (None, None),
            ):
                with self.subTest(stamp=stamp):
                    job["added_on"] = stamp
                    self.news.admitted_at["u"] = stamp
                    torrent, news = self.read()["jobs"]
                    self.assertEqual(torrent.get("age_seconds"), age)
                    self.assertEqual(news.get("age_seconds"), age)

    def test_usenet_age_tracks_committed_jobs_until_removal_or_restart(self):
        b = self.bridge
        news = self.news
        args = ("sonarr-usenet", "Fixture.nzb", b"fixture")
        with (
            self.listener(),
            patch.object(b.time, "time", return_value=100.25) as clock,
            patch.object(threading.Thread, "start"),
            patch.object(b, "submit_nzb", side_effect=b.UnsupportedNZB("private")),
        ):
            first = news.add(*args)
            self.assertEqual(self.read()["jobs"][0].get("age_seconds"), 0)
            clock.return_value = 110
            self.assertEqual(news.add(*args), first)
            self.assertEqual(self.read()["jobs"][0]["age_seconds"], 10)
            news.file(first, args[2])
            retry = news.add(*args)
            self.assertNotEqual(retry, first)
            clock.return_value = 115
            news.file(retry, args[2])
            rows = self.read()["jobs"]
            self.assertEqual([row["age_seconds"] for row in rows], [5, 15])
            for private in (first, retry, "private", "admitted_at"):
                self.assertNotIn(private, json.dumps(rows))
            with (
                patch.object(news, "save", side_effect=OSError),
                self.assertRaises(OSError),
            ):
                news.remove({"value": retry})
            self.assertEqual(self.read()["jobs"][0]["age_seconds"], 5)
            news.remove({"value": retry})
            self.assertEqual(news.admitted_at, {first: 100})
            self.assertEqual(self.read()["jobs"][0]["age_seconds"], 15)

        saved = news.path.read_bytes()
        self.assertNotIn(b"admitted_at", saved)
        self.assertNotIn(b"age_seconds", saved)
        self.news = b.Usenet(news.key)
        self.assertEqual(self.news.path.read_bytes(), saved)
        with self.listener():
            self.assertNotIn("age_seconds", self.read()["jobs"][0])

    def test_usenet_age_omits_unsaved_admissions(self):
        with (
            patch.object(threading.Thread, "start"),
            patch.object(self.news, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.news.add("sonarr-usenet", "Fixture.nzb", b"fixture")
        self.assertEqual(self.news.admitted_at, {})

    def test_usenet_clock_failure_cannot_refuse_a_committed_job(self):
        with (
            patch.object(threading.Thread, "start"),
            patch.object(self.bridge, "time", wraps=time) as clock,
        ):
            clock.time.side_effect = OSError
            uid = self.news.add("sonarr-usenet", "Fixture.nzb", b"fixture")
        self.assertIn(uid, self.news.jobs)
        self.assertNotIn(uid, self.news.admitted_at)
        with self.listener():
            self.assertNotIn("age_seconds", self.read()["jobs"][0])

    def test_snapshot_uses_only_fresh_matching_aggregate_evidence(self):
        b = self.bridge
        job = self.store.new_job("f" * 40, "Fixture", "sonarr-cloud")
        job["state"] = "stoppedUP"
        self.store.torrents[job["hash"]] = job
        history = b.ClientHistoryObserver(lambda *_: [job], None)
        b.Bridge.history = history
        evidence = {"targets": 3, "imported": 1, "failed": 0, "ignored": 1}
        result = {**b._history_result("partial", 3, 1), "import_evidence": evidence}
        with (
            self.listener(),
            patch.object(b, "client_history", return_value=result) as lookup,
        ):
            history._batch()
            history._poll()
            current = self.read()
            self.assertEqual(current["jobs"][0]["import_evidence"], evidence)
            self.assertEqual(current["jobs"][0]["outcome"], "partial")
            self.assertEqual(current["status"]["groups"][0]["outcome"], "partial")
            self.assertNotIn(job["hash"], json.dumps(current))
            self.store.torrents[job["hash"]] = dict(job)
            self.assertNotIn("import_evidence", self.read()["jobs"][0])
            self.store.torrents[job["hash"]] = job
            with patch.object(b.time, "monotonic", return_value=time.monotonic() + 301):
                self.assertNotIn("import_evidence", self.read()["jobs"][0])
            lookup.assert_called_once()

    def test_fixed_schema_uses_only_cached_evidence(self):
        b = self.bridge
        version = (BRIDGE_DIR / "VERSION").read_text().strip()
        job = self.store.new_job("f" * 40, "Épisode.S01E02", "sonarr-cloud")
        job.update(
            state="stoppedUP",
            message="raw-error",
            content_path="/private/dir",
            added_on=1799999900,
        )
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
        history._cache[id(job)] = (job, time.monotonic(), {"outcome": "imported"})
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
                patch.object(
                    history, "observation", wraps=history.observation
                ) as lookup,
            ):
                snapshot = self.read()
                lookup.assert_called_once_with(job, evict=False)
            self.assertEqual(
                snapshot,
                {
                    "version": version,
                    "total_jobs": 2,
                    "usenet_activity": {
                        "slots_limit": 2,
                        "slots_active": 0,
                        "slots_peak": 0,
                        "wait_ms": 0,
                        "wait_count": 0,
                        "probe_ms": 0,
                        "probe_count": 0,
                        "retries": 0,
                        "refusals": 0,
                        "admission_unavailable": 0,
                        "invalid_upload": 0,
                        "upload_busy": 0,
                        "slots_busy": 0,
                        "admission_rejected": 0,
                        "article_missing": 0,
                        "core_busy": 0,
                        "core_timeout": 0,
                        "core_failure": 0,
                        "core_malformed": 0,
                        "core_storage": 0,
                        "provider_timeout": 0,
                        "provider_other": 0,
                        "staging_failure": 0,
                        "bridge_storage": 0,
                        "journal_failure": 0,
                        "worker_failure": 0,
                        "transport_failure": 0,
                    },
                    "removals": {
                        "torrent_before_staging": 0,
                        "usenet_before_staging": 0,
                    },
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
                            "age_seconds": 100,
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
            history._cache[id(job)] = (
                job,
                time.monotonic() - 301,
                {"outcome": "imported"},
            )
            expired = self.read()
            self.assertEqual(expired["jobs"][0]["outcome"], "unknown")
            self.assertEqual(expired["status"]["groups"][1]["outcome"], "unknown")
            self.assertIn(id(job), history._cache)
            history._cache[id(job)] = (
                job,
                time.monotonic(),
                {"outcome": "raw-error", "import_evidence": {"private": job["hash"]}},
            )
            unknown = self.read()["jobs"][0]
            self.assertEqual(unknown["outcome"], "unknown")
            self.assertNotIn("import_evidence", unknown)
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
            self.password,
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
                    snapshot = self.read()
                    self.assertNotIn("usenet_activity", snapshot)
                    status = snapshot["status"]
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

    def test_malformed_requests_and_idle_connections_do_not_hold_the_reader(self):
        with patch.object(self.bridge.StatusHandler, "timeout", 0.2), self.listener():
            with socket.create_connection(("127.0.0.1", self.port), timeout=2) as idle:
                idle.sendall(b"GET / HTTP/1.1\r\n")
                self.assertEqual(idle.recv(1024), b"")
            with socket.create_connection(("127.0.0.1", self.port), timeout=2) as conn:
                conn.sendall(b"GET /private HTTP/2.0\r\n\r\n")
                with conn.makefile("rb") as stream:
                    response = stream.read()
                self.assertIn(b"400 Bad Request", response)
                self.assertIn(b"Cache-Control: no-store", response)
                self.assertNotIn(b"private", response)
            self.assertEqual(self.read()["jobs"], [])

    def test_status_port_cannot_match_padded_api_port(self):
        with (
            patch.object(self.bridge, "PORT", f"0{self.port}"),
            self.assertRaisesRegex(ValueError, "^invalid status port$"),
        ):
            self.bridge.status_address()

    def test_invalid_configuration_fails_before_listening(self):
        bridge = self.bridge
        for port in ("", "0", "65536", "08080", str(bridge.PORT), "private"):
            with (
                patch.dict(os.environ, {"BRIDGE_UI_PORT": port}),
                self.assertRaisesRegex(
                    SystemExit, "^Bridge status configuration unavailable$"
                ),
                self.listener(),
            ):
                self.fail("invalid port")
        for host in ("", "public.invalid", "8.8.8.8", "169.254.0.1", "224.0.0.1"):
            with (
                patch.dict(os.environ, {"BRIDGE_UI_BIND": host}),
                self.assertRaisesRegex(
                    SystemExit, "^Bridge status configuration unavailable$"
                ),
                self.listener(),
            ):
                self.fail("invalid bind")
        for host in ("10.0.0.2", "192.168.3.2", "172.16.0.7", "0.0.0.0"):
            with patch.dict(os.environ, {"BRIDGE_UI_BIND": host}):
                self.assertEqual(bridge.status_address(), (host, self.port))

    def test_server_unwind_and_listener_failures_release_resources(self):
        bridge = self.bridge
        with socket.socket() as occupied:
            occupied.bind(("127.0.0.1", self.port))
            occupied.listen()
            with (
                patch.object(bridge, "BridgeServer") as server,
                self.assertRaisesRegex(
                    SystemExit, "^Bridge status listener unavailable$"
                ),
            ):
                bridge.main([])
            bridge.log.assert_not_called()
            server.return_value.serve_forever.assert_not_called()
            server.return_value.server_close.assert_called_once()
        with (
            patch.object(bridge, "BridgeServer"),
            patch.object(
                threading.Thread, "start", side_effect=RuntimeError("private")
            ),
            self.assertRaisesRegex(SystemExit, "^Bridge status listener unavailable$"),
        ):
            bridge.main([])
        with (
            patch.object(bridge, "BridgeServer") as server,
            patch.object(bridge, "PORT", "08080"),
            patch.object(bridge.fcntl, "flock", wraps=bridge.fcntl.flock) as lock,
        ):
            server.return_value.serve_forever.side_effect = KeyboardInterrupt
            with self.assertRaises(KeyboardInterrupt):
                bridge.main([])
            self.addCleanup(os.close, lock.call_args.args[0])
            bridge.log.assert_called_once_with("Bridge listening on port 8080")
            server.return_value.server_close.assert_called_once()
        with self.assertRaises(OSError):
            self.read()

    def test_snapshot_failure_is_sanitized(self):
        with (
            patch.object(
                self.bridge, "dashboard_snapshot", side_effect=ValueError("private")
            ),
            self.listener(),
        ):
            status, _, body = self.request()
            self.assertEqual((status, body), (503, "Status unavailable"))

    def test_title_filter_includes_each_active_credential(self):
        self.password = "synthetic-download"
        self.news.key = "synthetic-news"
        for filename, value in (
            ("sonarr-key", "synthetic-series"),
            ("radarr-key", "synthetic-films"),
            ("flodni-token", "synthetic-core"),
        ):
            (self.root / filename).write_text(value)
        with self.listener():
            for name in (
                self.password,
                self.news.key,
                "synthetic-series",
                "synthetic-films",
                "synthetic-core",
            ):
                self.store.torrents[0] = {
                    "category": "sonarr-cloud",
                    "name": f"Episode.{name}",
                }
                self.assertEqual(self.read()["jobs"][0]["title"], "Hidden title")

    def test_large_journal_groups_all_stages_and_encodes_after_unlocking(self):
        for index in range(5000):
            self.store.torrents[index] = {
                "category": "sonarr-cloud",
                "state": "stoppedUP",
                "name": "<private>",
                "hash": "c" * 40,
            }
        self.store.torrents["pending"] = {"category": "radarr-cloud", "state": "metaDL"}
        self.store.torrents["bad"] = {"category": "radarr-cloud", "state": "error"}
        for state in ("Queued", "Completed", "Failed", "Paused"):
            self.news.jobs[state] = {"category": "sonarr-usenet", "status": state}

        encode = json.dumps

        def unlocked(*args, **kwargs):
            self.assertFalse(self.store.lock.locked())
            self.assertFalse(self.news.lock.locked())
            self.assertFalse(self.news.activity.lock.locked())
            return encode(*args, **kwargs)

        with (
            patch.object(self.bridge.json, "dumps", side_effect=unlocked),
            self.listener(),
        ):
            snapshot = self.read()
        self.assertEqual(len(snapshot["jobs"]), 200)
        self.assertEqual(snapshot["total_jobs"], 5006)
        self.assertNotIn("<private>", encode(snapshot))
        self.assertNotIn("c" * 40, encode(snapshot))
        self.assertCountEqual(
            [
                (group["protocol"], group["stage"], group["count"])
                for group in snapshot["status"]["groups"]
            ],
            [
                ("torrent", "in_progress", 1),
                ("torrent", "staged", 5000),
                ("torrent", "failed", 1),
                ("usenet", "in_progress", 1),
                ("usenet", "staged", 1),
                ("usenet", "failed", 1),
                ("usenet", "on_hold", 1),
            ],
        )
