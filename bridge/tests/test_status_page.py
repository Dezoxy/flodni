"""Read-only status listener, using temporary journals and loopback sockets."""

import base64
import contextlib
import http.client
import io
import os
import socket
import threading
from datetime import timedelta
from unittest.mock import patch

from test_bridge import LocalBridgeTest


def basic(value):
    return "Basic " + base64.b64encode(value.encode()).decode()


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


class StatusPageChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.api_password = "synthetic-api"
        self.secret = "synthetic-viewer"
        self.auth = basic("viewer:" + self.secret)
        self.password = self.root / "bridge-ui-password"
        self.password.write_text(self.secret + "\n")
        (self.root / "cloud-bridge-password").write_text(self.api_password)
        self.store = self.bridge.Store(self.root / "torrents.json")
        self.news = self.bridge.Usenet("a" * 32)
        self.port = free_port()
        os.environ["BRIDGE_UI_PORT"] = str(self.port)

    def listener(self, news=None):
        return self.bridge.status_listener(self.store, news, self.api_password)

    def request(self, path="/", *, method="GET", headers=(), port=None):
        with contextlib.closing(
            http.client.HTTPConnection("127.0.0.1", port or self.port, timeout=3)
        ) as conn:
            conn.putrequest(method, path)
            for key, value in headers:
                conn.putheader(key, value)
            conn.endheaders()
            with conn.getresponse() as reply:
                return reply.status, reply.headers, reply.read().decode()

    def read(self, **kwargs):
        return self.request(headers=[("Authorization", self.auth)], **kwargs)

    def test_listener_is_optional_and_cli_does_not_read_ui_files(self):
        bridge = self.bridge
        self.password.unlink()
        with patch("builtins.print"):
            bridge.main(["--version"])
        del os.environ["BRIDGE_UI_PORT"]
        with patch.object(bridge, "StatusServer") as constructor, self.listener():
            constructor.assert_not_called()

    def test_denials_are_fixed_private_and_do_not_read_journals(self):
        bridge = self.bridge
        output = io.StringIO()
        with (
            contextlib.redirect_stderr(output),
            patch.object(
                bridge, "status_snapshot", side_effect=AssertionError
            ) as snapshot,
            patch.object(bridge, "status_counts", side_effect=AssertionError) as counts,
            self.listener(self.news),
        ):
            for credentials in (
                [],
                [("Cookie", "SID=private")],
                [("Authorization", basic("viewer:" + self.api_password))],
                [("Authorization", basic("admin:" + self.secret))],
                [("Authorization", "Basic %%%")],
                [("Authorization", self.auth)] * 2,
            ):
                status, headers, body = self.request(headers=credentials)
                self.assertEqual((status, body), (401, "Authentication required"))
                self.assertIn("Basic", headers["WWW-Authenticate"])
                self.assertEqual(headers["Cache-Control"], "no-store")
                self.assertNotIn("Set-Cookie", headers)
            for path in (
                "/?",
                "/?private",
                "//",
                "/health",
                "/api",
                "/api/v2/auth/login",
                "/api/v2/torrents/delete",
            ):
                status, _, body = self.read(path=path)
                self.assertEqual((status, body), (404, "Not found"))
            for method in (
                "HEAD",
                "OPTIONS",
                "POST",
                "PUT",
                "DELETE",
                "PATCH",
                "PRIVATE",
            ):
                status, headers, body = self.read(method=method)
                self.assertEqual((status, headers["Allow"]), (405, "GET"))
                self.assertEqual(body, "" if method == "HEAD" else "Method not allowed")
            snapshot.assert_not_called()
            counts.assert_not_called()
        self.assertEqual(output.getvalue(), "")
        bridge.log.assert_not_called()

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
            self.assertEqual(self.read()[0], 200)

    def test_missing_or_corrupt_template_is_a_startup_error(self):
        for template in (None, "", "$unexpected"):
            with (
                self.subTest(template=template),
                patch.object(self.bridge, "__file__", str(self.root / "standalone.py")),
                self.assertRaisesRegex(
                    SystemExit, "^Bridge status configuration unavailable$"
                ),
            ):
                if template is not None:
                    (self.root / "status.html").write_text(template)
                with self.listener():
                    self.fail("unusable template")

    def test_authenticated_page_and_api_are_separate(self):
        bridge = self.bridge
        bridge.Bridge.password = self.api_password
        with (
            bridge.BridgeServer(("127.0.0.1", 0), bridge.Bridge) as api,
            self.listener() as status_server,
        ):
            self.assertEqual(status_server.server_address, ("127.0.0.1", self.port))
            worker = threading.Thread(target=api.serve_forever, args=(0.02,))
            worker.start()
            try:
                port = api.server_address[1]
                self.assertEqual(self.read(port=port)[0], 404)
                self.assertEqual(
                    self.read(port=port, path="/api/v2/torrents/info")[0], 403
                )
                status, headers, body = self.read()
                self.assertEqual(status, 200)
                self.assertIn("text/html", headers["Content-Type"])
                self.assertIn("default-src 'none'", headers["Content-Security-Policy"])
                self.assertIn(
                    "frame-ancestors 'none'", headers["Content-Security-Policy"]
                )
                self.assertEqual(headers["Cache-Control"], "no-store")
                self.assertEqual(headers["Referrer-Policy"], "no-referrer")
                self.assertEqual(headers["X-Content-Type-Options"], "nosniff")
                self.assertNotIn("Set-Cookie", headers)
                self.assertIn("No jobs", body)
                self.assertIn("Usenet disabled", body)
                self.assertIn('href="/"', body)
                self.assertIn("UTC", body)
                for marker in (
                    "<script",
                    "<form",
                    "https:",
                    "http:",
                    self.secret,
                    self.auth,
                    self.api_password,
                ):
                    self.assertNotIn(marker, body)
                self.assertFalse(bridge.Bridge.sessions)
            finally:
                api.shutdown()
                worker.join(2)
        self.assertEqual(status_server.socket.fileno(), -1)

    def test_snapshot_is_aggregate_only_and_import_remains_unknown(self):
        bridge = self.bridge
        raw = "<script>private/title?token=secret"
        for index in range(5000):
            self.store.torrents[index] = {
                "category": "sonarr-cloud",
                "state": "stoppedUP",
                "name": raw,
                "hash": "c" * 40,
                "content_path": raw,
            }
        self.store.torrents.update(
            {
                "pending": {"category": "radarr-cloud", "state": "metaDL"},
                "bad": {"category": "radarr-cloud", "state": "error", "message": raw},
                "other": {"category": raw, "state": raw},
            }
        )
        for i, (state, reason) in enumerate(
            [
                ("Queued", ""),
                ("Completed", ""),
                ("Failed", raw),
                ("Paused", raw),
                ("Paused", bridge.USENET_TEMPORARY),
                ("Paused", bridge.USENET_INTERRUPTED),
            ]
        ):
            self.news.jobs[i] = {
                "category": "sonarr-usenet",
                "status": state,
                "fail_message": reason,
                "digest": "d" * 64,
                "name": raw,
            }
        original = bridge.render_status

        def unlocked(*args):
            self.assertFalse(self.store.lock.locked())
            self.assertFalse(self.news.lock.locked())
            return original(*args)

        with (
            patch.object(bridge, "request", side_effect=AssertionError) as upstream,
            patch.object(bridge, "render_status", side_effect=unlocked),
            self.listener(self.news),
        ):
            status, _, body = self.read()
            self.assertEqual(status, 200)
            self.assertLess(len(body), 32000)
            self.assertIn("5,000", body)
            self.assertIn("5,009", body)
            self.assertIn("Sonarr", body)
            self.assertIn("Radarr", body)
            self.assertIn("Interrupted by restart", body)
            self.assertIn("Temporary Flodni or staging failure", body)
            self.assertIn("Reason unavailable", body)
            self.assertIn("On hold", body)
            self.assertIn("Failed", body)
            self.assertIn("Staged", body)
            self.assertEqual(body.count("<td>Unknown</td>"), 10)
            self.assertIn(
                'data-stage="Staged">Staged</span></td><td>—</td><td>Unknown</td><td>5,000</td>',
                body,
            )
            for marker in (
                "Confirmed",
                raw,
                "private/title",
                "c" * 40,
                "d" * 64,
                self.news.key,
            ):
                self.assertNotIn(marker, body)
            upstream.assert_not_called()
            with self.store.lock:
                self.assertEqual(self.read()[0], 503)
            with self.news.lock:
                self.assertEqual(self.read()[0], 503)

    def daily_counts(self):
        directory = os.open(self.root, os.O_DIRECTORY)
        self.addCleanup(os.close, directory)
        counts = self.bridge.DailyCounts(directory)
        self.bridge.Bridge.counts = counts
        return counts

    def test_cached_season_pack_is_one_current_job_and_never_a_final_check(self):
        bridge = self.bridge
        counts = self.daily_counts()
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
            self.listener(),
        ):
            for _ in range(2):
                status, _, body = self.read()
                self.assertEqual(status, 200)
                self.assertIn("History checks on", body)
                self.assertIn("<td>Imported</td><td>1</td>", body)
                self.assertIn("<td>Unknown</td><td>1</td>", body)
                self.assertIn("No final checks recorded", body)
                self.assertNotIn("<private>", body)
                self.assertNotIn(job["hash"], body)
                self.assertEqual(counts.days, {})
            with patch.object(observer, "_max_age", 0):
                self.assertIn("<td>Unknown</td><td>2</td>", self.read()[2])
            http.assert_not_called()
            lookup.assert_not_called()

    def test_only_staged_jobs_use_allowlisted_outcomes(self):
        bridge = self.bridge
        states = ("Completed", "Queued", "Paused", "Failed")
        for i, state in enumerate(states):
            self.news.jobs[i] = {"category": "radarr-usenet", "status": state}
        with (
            patch.object(bridge.Bridge, "history") as history,
            self.listener(self.news),
        ):
            for value, label in (
                ("unavailable", "Unavailable"),
                ("failed", "Failed"),
                ("mixed", "Mixed"),
                ("partial", "Partial"),
                ("<private>", "Unknown"),
            ):
                history.outcome.return_value = value
                body = self.read()[2]
                history.outcome.assert_called_once()
                self.assertIs(history.outcome.call_args.args[0], self.news.jobs[0])
                history.outcome.reset_mock()
                self.assertIn(f"<td>—</td><td>{label}</td><td>1</td>", body)
                self.assertNotIn("<private>", body)

    def test_saved_totals_survive_disabled_checks_and_exclude_stale_days(self):
        bridge = self.bridge
        counts = self.daily_counts()
        today = bridge.stats_day()
        counts.days = {
            (today - timedelta(days=30)).isoformat(): {
                "sonarr-cloud": {"client_imported_jobs": 9000},
            },
            (today - timedelta(days=29)).isoformat(): {
                "radarr-usenet": {"client_imported_jobs": 1, "client_imported_rows": 1},
            },
            today.isoformat(): {
                "sonarr-cloud": {
                    "client_imported_jobs": 1,
                    "client_failed_jobs": 2,
                    "client_unknown_jobs": 3,
                    "client_mixed_jobs": 4,
                    "client_partial_jobs": 5,
                    "client_unavailable_jobs": 6,
                    "client_overflow_jobs": 2,
                    "client_grabbed_rows": 1234,
                    "client_imported_rows": 3,
                    "client_failed_rows": 7,
                    "staged": 6000,
                    "jobs": 8000,
                },
            },
        }
        self.news.jobs[0] = {"category": "sonarr-usenet", "status": "Completed"}
        original = bridge.status_counts

        def unlocked(*args):
            self.assertFalse(self.store.lock.locked())
            self.assertFalse(self.news.lock.locked())
            return original(*args)

        with (
            patch.object(bridge, "stats_day", return_value=today),
            patch.object(bridge, "status_counts", side_effect=unlocked),
            self.listener(self.news),
        ):
            status, _, body = self.read()
            self.assertEqual(status, 200)
            self.assertFalse(counts.lock.locked())
            self.assertIn("History checks off", body)
            self.assertIn("<td>Unknown</td><td>1</td>", body)
            self.assertIn("Last 30 UTC days", body)
            self.assertIn("22 final jobs", body)
            self.assertIn("2 dropped checks", body)
            jobs, rows = body.split("Matching history rows")
            for label, number in (
                ("Imported", 2),
                ("Failed", 2),
                ("Unknown", 3),
                ("Mixed", 4),
                ("Partial", 5),
                ("Unavailable", 6),
            ):
                self.assertIn(f"<dt>{label}</dt><dd>{number}</dd>", jobs)
            for label, number in (("Grabbed", "1,234"), ("Imported", 4), ("Failed", 7)):
                self.assertIn(f"<dt>{label}</dt><dd>{number}</dd>", rows)
            for value in ("9,000", "8,000", "6,000"):
                self.assertNotIn(value, body)

    def test_busy_or_degraded_counts_leave_current_rows_available(self):
        counts = self.daily_counts()
        counts.record("sonarr-cloud", client_imported_jobs=1000)
        self.store.torrents[0] = {"category": "sonarr-cloud", "state": "metaDL"}

        def unavailable():
            status, _, body = self.read()
            self.assertEqual(status, 200)
            self.assertIn("Saved counts unavailable", body)
            self.assertIn("<td>Unknown</td><td>1</td>", body)
            self.assertNotIn("1,000", body)
            self.assertNotIn("No final checks recorded", body)
            self.assertNotIn("<private>", body)

        with self.listener():
            with counts.lock:
                unavailable()
            with patch.object(counts, "degraded", True):
                unavailable()
            day = next(iter(counts.days.values()))
            day["sonarr-cloud"] = {"client_imported_jobs": "<private>"}
            unavailable()
            counts.days = {"invalid": day}
            unavailable()

    def test_unavailable_backend_and_sanitized_render_failure(self):
        with patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "1"}), self.listener():
            self.assertIn("Usenet unavailable", self.read()[2])
            with patch.object(
                self.bridge, "render_status", side_effect=ValueError("private")
            ):
                status, _, body = self.read()
                self.assertEqual((status, body), (503, "Status unavailable"))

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
        for value in (
            b"",
            self.api_password.encode(),
            self.news.key.encode(),
            b"one\ntwo",
            b"\xff",
            b"x" * 4097,
            None,
        ):
            if value is None:
                self.password.unlink()
            else:
                self.password.write_bytes(value)
            with (
                self.assertRaisesRegex(
                    SystemExit, "^Bridge status configuration unavailable$"
                ),
                self.listener(self.news),
            ):
                self.fail("invalid password")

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
