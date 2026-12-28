"""Exercise bridge boundary behavior without external services or real releases."""

import contextlib
import errno
import http.client
import io
import json
import os
import select
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.error
import urllib.parse
from http.server import BaseHTTPRequestHandler
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

from test_bridge import FLODNI_FIXTURE_TOKEN, LocalBridgeTest
from test_client_history import START, TORRENT, page
from test_sonarr_grabs import grab


class QBitBoundaries(LocalBridgeTest):
    password = "synthetic-pässword"
    info_hash = "a" * 40

    def setUp(self):
        super().setUp()
        self.bridge.Bridge.password = self.password
        self.bridge.Bridge.store = self.bridge.Store(self.root / "torrents.json")
        self.pending_job(
            self.bridge.Bridge.store, self.info_hash, "Synthetic", "sonarr-cloud"
        )
        self.server = urllib.parse.urlsplit(self.serve(self.bridge.Bridge))

    def call(
        self, method, path, *, fields=None, cookie="", raw=None, length=None, extra=()
    ):
        headers = {"Cookie": cookie}
        if fields is not None:
            raw = urllib.parse.urlencode(fields).encode()
            headers["Content-Type"] = "application/x-www-form-urlencoded"
        if length is not None:
            headers["Content-Length"] = str(length)
        conn = http.client.HTTPConnection(
            self.server.hostname, self.server.port, timeout=3
        )
        try:
            if extra:
                conn.putrequest(
                    method,
                    path,
                    skip_host=any(key.lower() == "host" for key, _ in extra),
                )
                if raw is not None and length is None:
                    headers["Content-Length"] = str(len(raw))
                for key, value in (*headers.items(), *extra):
                    conn.putheader(key, value)
                conn.endheaders(raw)
            else:
                conn.request(method, path, body=raw, headers=headers)
            with conn.getresponse() as response:
                return response.status, response.read(), dict(response.getheaders())
        finally:
            conn.close()

    def login(self):
        status, body, headers = self.call(
            "POST", "/api/v2/auth/login", fields={"password": self.password}
        )
        self.assertEqual((status, body), (200, b"Ok."))
        return headers["Set-Cookie"]

    def test_login_password_is_post_form_only_and_cookie_is_same_site(self):
        path = "/api/v2/auth/login?" + urllib.parse.urlencode(
            {"password": self.password}
        )
        status, _, headers = self.call("GET", path)
        self.assertEqual((status, headers["Allow"]), (405, "POST"))
        status, body, headers = self.call("POST", path, fields={})
        self.assertEqual((status, body), (200, b"Fails."))
        self.assertNotIn("Set-Cookie", headers)
        cookie = self.login()
        self.assertIn("HttpOnly", cookie)
        self.assertIn("SameSite=Strict", cookie)

    def test_temporary_saturation_recommends_retry_without_partial_claims(self):
        cookie = self.login()
        store = self.bridge.Bridge.store
        hashes = [f"{i:040x}" for i in range(10)]

        def add(batch):
            return self.call(
                "POST",
                "/api/v2/torrents/add",
                cookie=cookie,
                fields={
                    "category": "sonarr-cloud",
                    "urls": "\n".join(f"magnet:?xt=urn:btih:{h}" for h in batch),
                },
            )

        def oversized():
            before = store.path.read_bytes()
            status, body, headers = add(hashes[1:10])
            self.assertEqual((status, body), (200, b"Fails."))
            self.assertEqual(
                headers["X-Flodni-Torrent-Hint"],
                "Split into batches of at most 8 new torrents",
            )
            self.assertNotIn("Retry-After", headers)
            self.assertEqual(store.path.read_bytes(), before)

        with patch.object(self.bridge.Store, "drain", return_value=None):
            oversized()
            self.assertEqual(add(hashes[:1])[:2], (200, b"Ok."))
            oversized()  # A permanent limit still applies while workers are occupied.
            self.assertEqual(add(hashes[:7])[:2], (200, b"Ok."))
            status, body, headers = add(hashes[7:9])
            self.assertEqual(
                (status, body, headers["Retry-After"]), (503, b"busy", "5")
            )
            self.assertNotIn("X-Flodni-Torrent-Hint", headers)
            self.assertIsNone(store.get(hashes[7]))
            self.assertIsNone(store.get(hashes[8]))
            self.assertEqual(add(hashes[:8] + hashes[:8])[:2], (200, b"Ok."))

    def test_get_cannot_add_or_delete_even_with_a_valid_session(self):
        cookie = self.login().split(";", 1)[0]
        for path in (
            "/api/v2/torrents/add?category=sonarr-cloud&urls=magnet:invalid",
            "/api/v2/torrents/delete?hashes=all&deleteFiles=true",
        ):
            status, _, headers = self.call("GET", path, cookie=cookie)
            self.assertEqual((status, headers["Allow"]), (405, "POST"))
        self.assertIsNotNone(self.bridge.Bridge.store.get(self.info_hash))
        status, body, _ = self.call(
            "POST", "/api/v2/torrents/delete", fields={"hashes": "all"}, cookie=cookie
        )
        self.assertEqual((status, body), (200, b""))
        self.assertIsNone(self.bridge.Bridge.store.get(self.info_hash))

    def test_browser_write_routes_reject_invalid_origins_before_side_effects(self):
        cookie = self.login().split(";", 1)[0]
        origin = f"http://{self.server.netloc}"
        good_origin = ("Origin", origin)
        invalid_headers = [
            (("Origin", "http://foreign.example.invalid"),),
            (("Origin", origin.replace("http://", "https://")),),
            (("Origin", f"http://{self.server.hostname}:0"),),
            (("Origin", f"http://{self.server.hostname}"),),
            (("Origin", f"http://{self.server.hostname}:99999"),),
            (("Origin", f"{origin}/"),),
            (("Origin", f"{origin}?query"),),
            (("Origin", f"{origin}#fragment"),),
            (("Origin", f"http://unused@{self.server.netloc}"),),
            (("Origin", "http://[invalid]"),),
            (("Origin", "null"),),
            (("Origin", ""),),
            (("Origin", f"{origin}, {origin}"),),
            (good_origin, good_origin),
            (good_origin, ("Host", self.server.netloc), ("Host", self.server.netloc)),
            (good_origin, ("Host", self.server.netloc + "/path")),
            (("Sec-Fetch-Site", "cross-site"),),
            (good_origin, ("Sec-Fetch-Site", "same-site")),
            (
                good_origin,
                ("Sec-Fetch-Site", "same-origin"),
                ("Sec-Fetch-Site", "same-origin"),
            ),
        ]
        routes = (
            ("/api/v2/auth/login", {"password": self.password}),
            ("/api/v2/torrents/add", {"category": "sonarr-cloud"}),
            ("/api/v2/torrents/delete", {"hashes": "all"}),
        )
        for path, fields in routes:
            for extra in invalid_headers:
                with self.subTest(path=path, extra=extra):
                    status, body, headers = self.call(
                        "POST", path, fields=fields, cookie=cookie, extra=extra
                    )
                    self.assertEqual((status, body), (403, b"Forbidden"))
                    self.assertNotIn("Set-Cookie", headers)
        self.assertIsNotNone(self.bridge.Bridge.store.get(self.info_hash))

    def test_browser_write_routes_accept_same_origin_and_native_requests(self):
        origins = (
            (),
            (
                ("Origin", f"http://{self.server.netloc}"),
                ("Sec-Fetch-Site", "same-origin"),
            ),
            (
                ("Host", "Bridge.Example.Invalid:80"),
                ("Origin", "http://bridge.example.invalid"),
            ),
            (("Host", "[::1]:8080"), ("Origin", "http://[::1]:8080")),
        )
        for extra in origins:
            with self.subTest(extra=extra):
                status, body, headers = self.call(
                    "POST",
                    "/api/v2/auth/login",
                    fields={"password": self.password},
                    extra=extra,
                )
                self.assertEqual((status, body), (200, b"Ok."))
                cookie = headers["Set-Cookie"].split(";", 1)[0]
                status, body, _ = self.call(
                    "POST",
                    "/api/v2/torrents/add",
                    fields={"category": "sonarr-cloud"},
                    cookie=cookie,
                    extra=extra,
                )
                self.assertEqual((status, body), (200, b"Fails."))
                status, body, _ = self.call(
                    "POST",
                    "/api/v2/torrents/delete",
                    fields={"hashes": "all"},
                    cookie=cookie,
                    extra=extra,
                )
                self.assertEqual((status, body), (200, b""))

    def test_authenticated_read_routes_and_invalid_form_lengths(self):
        cookie = self.login().split(";", 1)[0]
        for path, want in (
            ("/health", b"ok"),
            ("/api/v2/app/version", self.bridge.APP_VERSION.encode()),
            ("/api/v2/app/webapiVersion", self.bridge.WEBAPI_VERSION.encode()),
        ):
            status, body, _ = self.call("GET", path, cookie=cookie)
            self.assertEqual((status, body), (200, want))
        status, body, _ = self.call("GET", "/api/v2/torrents/categories", cookie=cookie)
        self.assertEqual(status, 200)
        self.assertEqual(set(json.loads(body)), set(self.bridge.CATEGORIES))
        status, body, _ = self.call(
            "GET", "/api/v2/torrents/properties?hash=" + self.info_hash, cookie=cookie
        )
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(body)["total_size"], 0)
        for path in ("/absent", "/api/v2/absent", "/api/v2/torrents/files?hash=absent"):
            self.assertEqual(self.call("GET", path, cookie=cookie)[0], 404)
        for length in (-1, 16 * 1024 * 1024 + 1):
            self.assertEqual(
                self.call("POST", "/api/v2/torrents/add", cookie=cookie, length=length)[
                    0
                ],
                500,
            )


class DirectUpstreamBoundary(LocalBridgeTest):
    def test_environment_proxy_cannot_receive_private_credentials(self):
        upstream_calls = []
        proxy_calls = []

        class Receiver(BaseHTTPRequestHandler):
            def do_GET(self):
                upstream_calls.append((self.path, self.headers.get("Authorization")))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"ok":true}')

            def log_message(self, *_):
                pass

        class Proxy(BaseHTTPRequestHandler):
            def do_GET(self):
                proxy_calls.append(self.headers.get("Authorization"))
                self.send_response(502)
                self.end_headers()

            def log_message(self, *_):
                pass

        upstream = self.serve(Receiver)
        proxy = self.serve(Proxy)
        with patch.dict(os.environ, {"http_proxy": proxy, "no_proxy": ""}):
            bridge = self.load_bridge()
        bridge.FLODNI_TOKEN_FILE.write_text(FLODNI_FIXTURE_TOKEN)
        self.assertEqual(
            bridge.request(upstream + "/health", headers=bridge.flodni_auth()),
            {"ok": True},
        )
        self.assertEqual(
            upstream_calls, [("/health", "Bearer " + FLODNI_FIXTURE_TOKEN)]
        )
        self.assertEqual(proxy_calls, [])


class MetadataBoundaries(LocalBridgeTest):
    def test_strict_bencode_rejects_bad_tokens_and_non_dictionary_metadata(self):
        for data in (
            b"",
            b"x",
            b"01:x",
            b"9:x",
            b"li1e",
            b"l" * 257,
            b"di1e1:xe",
            b"de",
            b"lde",
            b"d4:info1:xe",
            b"d4:infod4:namei1eee",
            b"d13:announce-listli3ee4:infodee",
        ):
            with self.subTest(data=data), self.assertRaises(ValueError):
                self.bridge.torrent_metadata(data)
        decoded, end = self.bridge.bdecode(b"l0:i-1ee")
        self.assertEqual((decoded, end), ([b"", -1], 8))

    def test_metainfo_lists_are_deduplicated_and_name_remains_unicode(self):
        info = b"d4:name6:" + "Árví".encode() + b"7:privatei1ee"
        metainfo = b"d8:announce3:one13:announce-listll3:one3:twoee4:info" + info + b"e"
        _, name, trackers, private = self.bridge.torrent_metadata(metainfo)
        self.assertEqual((name, trackers, private), ("Árví", ["one", "two"], 1))
        magnet = "magnet:?xt=urn:other:a&xt=urn:btih:bad&xt=urn:btih:" + "F" * 40
        with self.assertRaises(ValueError):
            self.bridge.magnet_identity(magnet)
        with self.assertRaises(ValueError):
            self.bridge.magnet_identity("magnet:?xt=urn:btih:bad")

    def test_tracker_scrape_checks_transaction_and_retries_timeouts(self):
        bridge = self.bridge
        fake = MagicMock()
        fake.__enter__.return_value = fake
        connection = struct.pack(">IIQ", 0, 7, 99)
        wrong_transaction = struct.pack(">IIIII", 2, 55, 10, 0, 0)
        good = struct.pack(">IIIII", 2, 8, 24, 0, 0)
        fake.recvfrom.side_effect = [
            (connection, None),
            (wrong_transaction, None),
            (good, None),
        ]
        tracker = "udp://127.0.0.1:123/announce"
        with (
            patch.object(bridge.socket, "socket", return_value=fake),
            patch.object(bridge.secrets, "randbits", side_effect=[7, 8, 9]),
        ):
            self.assertEqual(bridge.scrape_udp(tracker, "a" * 40), 24)
            fake.recvfrom.side_effect = TimeoutError
            with self.assertRaises(TimeoutError):
                bridge.scrape_udp(tracker, "a" * 40, tries=1)
        with self.assertRaises(ValueError):
            bridge.scrape_udp("http://127.0.0.1/announce", "a" * 40)
        scrape = MagicMock(side_effect=[TimeoutError, 3, 10])
        self.assertEqual(bridge.public_seeders("a" * 40, ["a", "b", "c"], scrape), 10)

    def test_grab_polling_retries_until_history_or_deadline(self):
        bridge = self.bridge
        records = [grab(1), grab(2, 2)]
        with (
            patch.object(bridge, "app_get", side_effect=[page(), page(*records)]),
            patch.object(bridge.time, "monotonic", side_effect=[10, 11]),
            patch.object(bridge.time, "sleep") as sleep,
        ):
            self.assertEqual(
                bridge.grab_history("sonarr", TORRENT, added_on=START), records
            )
            sleep.assert_called_once_with(3)
        with (
            patch.object(bridge, "app_get", return_value=page()),
            patch.object(
                bridge.time, "monotonic", side_effect=[0, bridge.HISTORY_WAIT + 1]
            ),
            self.assertRaises(LookupError),
        ):
            bridge.grab_history("sonarr", TORRENT, added_on=START)

    def test_sonarr_history_rechecks_one_row_after_settling(self):
        bridge = self.bridge
        first = [grab(2, 2)]
        complete = [*first, grab(3, 3), grab(4)]
        for refreshed in (complete, first, []):
            with (
                self.subTest(refreshed=refreshed),
                patch.object(
                    bridge,
                    "app_get",
                    side_effect=[page(*first), page(*refreshed)],
                ) as get,
                patch.object(bridge.time, "monotonic", side_effect=[0, 100, 103]),
                patch.object(bridge.time, "sleep") as sleep,
            ):
                self.assertEqual(
                    bridge.grab_history("sonarr", TORRENT, added_on=START),
                    refreshed or first,
                )
                self.assertEqual(get.call_count, 2)
                self.assertEqual(get.call_args_list[1].args, get.call_args_list[0].args)
                self.assertEqual(get.call_args.kwargs, {"timeout": 17})
                sleep.assert_called_once_with(3)

    def test_single_history_row_does_not_wait_for_radarr_or_past_deadline(self):
        bridge = self.bridge
        records = [grab(2, 2)]
        for app, times, delays in (
            ("radarr", [0], []),
            ("sonarr", [0, bridge.HISTORY_WAIT - 1], []),
            ("sonarr", [0, bridge.HISTORY_WAIT - 4, bridge.HISTORY_WAIT], [3]),
        ):
            with (
                self.subTest(app=app, times=times),
                patch.object(bridge, "app_get", return_value=page(*records)) as get,
                patch.object(bridge.time, "monotonic", side_effect=times),
                patch.object(bridge.time, "sleep") as sleep,
            ):
                self.assertEqual(
                    bridge.grab_history(app, TORRENT, added_on=START), records
                )
                get.assert_called_once()
                self.assertEqual(
                    [call.args[0] for call in sleep.call_args_list], delays
                )

    def test_optional_sonarr_history_refresh_preserves_row_on_transient_failures(self):
        bridge = self.bridge
        records = [grab(2, 2)]
        for error in (
            TimeoutError("synthetic private detail"),
            urllib.error.URLError("synthetic private detail"),
            urllib.error.HTTPError(
                "http://synthetic.invalid",
                503,
                "synthetic private detail",
                None,
                io.BytesIO(),
            ),
            urllib.error.HTTPError(
                "http://synthetic.invalid",
                429,
                "synthetic private detail",
                None,
                io.BytesIO(),
            ),
        ):
            bridge.log.reset_mock()
            with (
                self.subTest(error=type(error), code=getattr(error, "code", None)),
                patch.object(bridge, "app_get", side_effect=[page(*records), error]),
                patch.object(bridge.time, "monotonic", side_effect=[0, 100, 103]),
                patch.object(bridge.time, "sleep"),
            ):
                self.assertEqual(
                    bridge.grab_history("sonarr", TORRENT, added_on=START), records
                )
                bridge.log.assert_called_once_with(
                    "Sonarr history refresh temporarily unavailable; using the initial grab record"
                )
                if isinstance(error, urllib.error.HTTPError):
                    self.assertTrue(error.fp.closed)

    def test_sonarr_history_keeps_initial_and_nontransient_errors_visible(self):
        bridge = self.bridge
        records = [grab(2, 2)]
        for first, error in (
            (True, TimeoutError("synthetic private detail")),
            (False, FileNotFoundError("synthetic missing key")),
            (
                False,
                urllib.error.HTTPError(
                    "http://synthetic.invalid", 403, "", None, io.BytesIO()
                ),
            ),
            (
                False,
                urllib.error.HTTPError(
                    "http://synthetic.invalid", 501, "", None, io.BytesIO()
                ),
            ),
        ):
            replies = [error] if first else [page(*records), error]
            with (
                self.subTest(
                    first=first, error=type(error), code=getattr(error, "code", None)
                ),
                patch.object(bridge, "app_get", side_effect=replies),
                patch.object(bridge.time, "monotonic", side_effect=[0, 100, 103]),
                patch.object(bridge.time, "sleep"),
                self.assertRaises(type(error)),
            ):
                bridge.grab_history("sonarr", TORRENT, added_on=START)
        bridge.log.assert_not_called()

    def test_library_metadata_requires_one_season_and_preserves_episode_identity(self):
        bridge = self.bridge
        series = {"id": 7, "title": "Synthetic", "firstAired": "2020-03-04T00:00:00Z"}
        ep = {"id": 1, "seriesId": 7, "seasonNumber": 1, "episodeNumber": 3}
        records = [{"seriesId": 7, "episodeId": 1}]
        with (
            patch.object(bridge, "grab_history", return_value=records),
            patch.object(bridge, "app_get", side_effect=[series, ep]),
        ):
            self.assertEqual(
                bridge.library_request("sonarr", TORRENT, added_on=START),
                {
                    "type": "tv",
                    "title": "Synthetic",
                    "season": 1,
                    "episode": 3,
                    "first_air_date": "2020-03-04",
                },
            )
        records.append({"seriesId": 7, "episodeId": 2})
        second = {**ep, "id": 2, "episodeNumber": 4}
        for episodes in ([ep, second], [ep, {**second, "seasonNumber": 2}]):
            with (
                patch.object(bridge, "grab_history", return_value=records),
                patch.object(
                    bridge,
                    "app_get",
                    side_effect=[{"id": 7, "title": "Synthetic"}, *episodes],
                ),
            ):
                if episodes[0]["seasonNumber"] != episodes[1]["seasonNumber"]:
                    with self.assertRaises(ValueError):
                        bridge.library_request("sonarr", TORRENT, added_on=START)
                else:
                    self.assertEqual(
                        bridge.library_request("sonarr", TORRENT, added_on=START),
                        {"type": "tv", "title": "Synthetic", "season": 1},
                    )


class RecoveryBoundaries(LocalBridgeTest):
    key = "a" * 32

    def usenet_row(self, uid, status="Queued", category="sonarr-usenet"):
        return {
            "category": category,
            "nzo_id": uid,
            "digest": "a" * 64,
            "name": self.bridge.release_title("Á" * 100 + "📽.NZB"),
            "status": status,
            "bytes": 0,
            "fail_message": "",
        }

    def test_journal_rejects_truncated_non_regular_and_unsafe_records(self):
        bridge = self.bridge
        journal = self.root / "usenet.json"
        uid = "a" * 32
        row = self.usenet_row(uid)
        for text in (
            '{"incomplete":',
            "[]",
            json.dumps({uid: {**row, "name": "../bad"}}),
        ):
            journal.write_text(text)
            with self.assertRaises(ValueError):
                bridge.Usenet(self.key)
            self.assertEqual(journal.read_text(), text)
        journal.unlink()
        os.mkfifo(journal)
        with self.assertRaisesRegex(ValueError, "job journal"):
            bridge.Usenet(self.key)

    def test_recovered_queue_paginates_without_disclosing_digests(self):
        bridge = self.bridge
        ids = ["a" * 32, "b" * 32, "c" * 32, "d" * 32]
        rows = [self.usenet_row(uid) for uid in ids]
        rows[1].update(status="Failed", fail_message=bridge.USENET_TEMPORARY)
        rows[2].update(category="radarr-usenet")
        rows[3].update(status="Completed")
        (self.root / "usenet.json").write_text(
            json.dumps(dict(zip(ids, rows, strict=True)))
        )
        backend = bridge.Usenet(self.key)
        page = backend.poll(
            "queue", {"category": "sonarr-usenet", "start": "1", "limit": "1"}
        )
        (item,) = page["queue"]["slots"]
        self.assertEqual(item["nzo_id"], ids[0])
        self.assertEqual(item["status"], "Paused")
        self.assertEqual(len(item["filename"].encode()), 160)
        self.assertNotIn("digest", item)
        self.assertEqual(backend.jobs[ids[1]]["status"], "Paused")
        (done,) = backend.poll("history", {"start": "0", "limit": "1"})["history"][
            "slots"
        ]
        self.assertEqual(done["nzo_id"], ids[3])
        self.assertNotIn("digest", done)
        backend.remove({"value": ids[3], "category": "radarr-usenet"})
        self.assertIn(ids[3], backend.jobs)
        with self.assertRaises(ValueError):
            backend.poll("queue", {"start": "-1"})

    def test_paginated_queue_matches_newest_first_order_over_one_thousand_jobs(self):
        ids = [f"{i:012x}" + "0" * 20 for i in range(1000)]
        rows = {uid: self.usenet_row(uid) for uid in ids}
        (self.root / "usenet.json").write_text(json.dumps(rows))
        backend = self.bridge.Usenet(self.key)
        actual = []
        for start in range(0, len(ids) + 1, 73):
            page = backend.poll(
                "queue",
                {"category": "sonarr-usenet", "start": str(start), "limit": "73"},
            )["queue"]["slots"]
            actual.extend(item["nzo_id"] for item in page)
        self.assertEqual(actual, ids[::-1])
        self.assertEqual(backend.poll("queue", {"start": "1000"})["queue"]["slots"], [])

    def test_no_resurrected_job_when_probe_errors_after_removal(self):
        bridge = self.bridge
        backend = bridge.Usenet(self.key)
        started = threading.Event()
        release = threading.Event()
        finished = threading.Event()
        worker = backend.file

        def fail_probe(_data):
            started.set()
            if not release.wait(5):
                raise AssertionError("test did not release probe")
            raise TimeoutError

        def signal(*args):
            try:
                worker(*args)
            finally:
                finished.set()

        with (
            patch.object(bridge, "submit_nzb", side_effect=fail_probe),
            patch.object(backend, "file", side_effect=signal),
        ):
            uid = backend.add("sonarr-usenet", "Synthetic.nzb", b"<nzb/>")
            try:
                self.assertTrue(started.wait(5))
                backend.remove({"value": uid})
            finally:
                release.set()
            self.assertTrue(finished.wait(5))
        self.assertEqual(backend.jobs, {})
        self.assertEqual(json.loads((self.root / "usenet.json").read_text()), {})

    def test_usenet_journal_permission_failure_leaves_job_retryable(self):
        bridge = self.bridge
        backend = bridge.Usenet(self.key)
        journal = self.root / "usenet.json"

        def fail_open(*_args, **_kwargs):
            raise PermissionError(errno.EACCES, "fixture")

        with (
            patch.object(bridge.tempfile, "NamedTemporaryFile", side_effect=fail_open),
            self.assertRaises(PermissionError),
        ):
            backend.add("sonarr-usenet", "Synthetic.nzb", b"<nzb/>")
        self.assertEqual(backend.jobs, {})
        self.assertEqual(json.loads(journal.read_text()), {})
        self.assertTrue(backend.slots.acquire(blocking=False))
        self.assertTrue(backend.slots.acquire(blocking=False))
        backend.slots.release()
        backend.slots.release()

    def test_real_kernel_write_limit_preserves_journal(self):
        # The child owns its file-size limit. The kernel rejects the actual journal
        # write while ordinary developer files and the host process stay untouched.
        journal = self.root / "limited.json"
        source = self.bridge.__file__
        result = subprocess.run(
            [
                sys.executable,
                "-c",
                (
                    "import errno, importlib.util, resource, signal, sys\n"
                    "from pathlib import Path\n"
                    "spec = importlib.util.spec_from_file_location('bridge', sys.argv[1])\n"
                    "bridge = importlib.util.module_from_spec(spec); spec.loader.exec_module(bridge)\n"
                    "path = Path(sys.argv[2]); store = bridge.Store(path)\n"
                    "signal.signal(signal.SIGXFSZ, signal.SIG_IGN)\n"
                    "resource.setrlimit(resource.RLIMIT_FSIZE, (4, 4))\n"
                    "try:\n"
                    "    store.claim([('a' * 40, 'Synthetic', None, None)], 'radarr-cloud')\n"
                    "except OSError as err:\n"
                    "    sys.exit(0 if err.errno == errno.EFBIG and not store.all() else 2)\n"
                    "else:\n"
                    "    sys.exit(3)\n"
                ),
                source,
                str(journal),
            ],
            capture_output=True,
            check=False,
            timeout=5,
            env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
        )
        self.assertEqual(result.returncode, 0, result.stderr.decode())
        self.assertEqual(journal.read_bytes(), b"{}")
        self.assertEqual(list(self.root.iterdir()), [journal])

    def test_nzb_manifest_name_and_path_boundaries(self):
        bridge = self.bridge
        release = "a" * 64
        valid = f"usenet/{release}/Sample.mkv"
        self.assertEqual(
            bridge.nzb_files({"id": release, "files": [{"path": valid, "size": 1}]}),
            ([valid], 1),
        )
        for item, uid in (
            ({"path": valid, "size": -1}, release),
            ({"path": valid, "size": 1}, "../" + release),
            ({"path": valid, "size": True}, release),
            ({"path": f"usenet/{release}/.sample.mkv", "size": 1}, release),
            ({"path": f"usenet/{release}/" + "é" * 126 + ".mkv", "size": 1}, release),
        ):
            with self.subTest(item=item), self.assertRaises(ValueError):
                bridge.nzb_files({"id": uid, "files": [item]})

    @unittest.skipUnless(Path("/dev/full").exists(), "requires Linux /dev/full")
    def test_real_enospc_on_journal_write_does_not_consume_a_slot(self):
        bridge = self.bridge
        backend = bridge.Usenet(self.key)
        journal = self.root / "usenet.json"
        with (
            tempfile.NamedTemporaryFile(
                mode="w", dir=self.root, delete=False
            ) as staged,
            open("/dev/full", "wb", buffering=0) as disk,
        ):
            staged.write = lambda value: disk.write(value.encode())
            with (
                patch.object(
                    bridge.tempfile,
                    "NamedTemporaryFile",
                    return_value=contextlib.nullcontext(staged),
                ),
                self.assertRaises(OSError) as caught,
            ):
                backend.add("sonarr-usenet", "Synthetic.nzb", b"<nzb/>")
        self.assertEqual(caught.exception.errno, errno.ENOSPC)
        self.assertFalse(Path(staged.name).exists())
        self.assertEqual(backend.jobs, {})
        self.assertEqual(journal.read_bytes(), b"{}")
        self.assertTrue(backend.slots.acquire(blocking=False))
        self.assertTrue(backend.slots.acquire(blocking=False))
        backend.slots.release()
        backend.slots.release()

    def test_real_staging_permissions_refuse_to_enable_sab(self):
        root = self.bridge.LINK_ROOT
        root.mkdir()
        (self.root / "cloud-bridge-usenet-key").write_text(self.key)
        self.root.chmod(0o755)
        root.chmod(0o555)
        self.addCleanup(root.chmod, 0o755)
        result = subprocess.run(
            [
                sys.executable,
                "-c",
                (
                    "import importlib.util, os, sys\n"
                    "if os.geteuid() == 0:\n"
                    "    os.setgroups([]); os.setgid(65534); os.setuid(65534)\n"
                    "spec = importlib.util.spec_from_file_location('bridge', sys.argv[1])\n"
                    "bridge = importlib.util.module_from_spec(spec); spec.loader.exec_module(bridge)\n"
                    "sys.exit(0 if bridge.Usenet.from_env() is None else 2)\n"
                ),
                self.bridge.__file__,
            ],
            capture_output=True,
            check=False,
            timeout=5,
            env={
                **os.environ,
                "PYTHONDONTWRITEBYTECODE": "1",
                "FLODNI_USENET_ENABLED": "1",
            },
        )
        self.assertEqual(result.returncode, 0, result.stderr.decode())
        self.assertIn(b"Usenet unavailable: check category folders", result.stdout)
        self.assertEqual(list(root.iterdir()), [])
        self.assertFalse((self.root / "usenet.json").exists())

    def test_loopback_provider_outage_holds_jobs_without_false_rejection(self):
        bridge = self.bridge
        with (
            socket.socket() as offline,
            patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "1"}),
        ):
            offline.bind(("127.0.0.1", 0))
            bridge.FLODNI_URL = f"http://127.0.0.1:{offline.getsockname()[1]}"
            key = self.root / "cloud-bridge-usenet-key"
            key.write_text(self.key)
            backend = bridge.Usenet.from_env()
            self.assertIsNotNone(backend)
            with patch.object(bridge.threading, "Thread") as thread:
                uid = backend.add("sonarr-usenet", "Synthetic.nzb", b"<nzb/>")
            args = thread.call_args.kwargs["args"]
            backend.file(*args)
        (item,) = backend.poll("queue", {})["queue"]["slots"]
        self.assertEqual(item["nzo_id"], uid)
        self.assertEqual(item["status"], "Paused")
        self.assertEqual(backend.poll("history", {})["history"]["slots"], [])
        self.assertEqual(backend.jobs[uid]["fail_message"], bridge.USENET_TEMPORARY)


class BridgeStartupBoundaries(LocalBridgeTest):
    @contextlib.contextmanager
    def bridge_process(self, links, *, run="bridge.main([])"):
        # Keep the real startup path but bind only to loopback on a test host.
        with socket.socket() as chosen:
            chosen.bind(("127.0.0.1", 0))
            port = chosen.getsockname()[1]
        with subprocess.Popen(
            [
                sys.executable,
                "-B",
                "-c",
                (
                    "import flodni_bridge as bridge\n"
                    "server = bridge.BridgeServer\n"
                    "bridge.BridgeServer = lambda addr, h: server(('127.0.0.1', addr[1]), h)\n"
                    + run
                ),
            ],
            cwd=Path(self.bridge.__file__).parent,
            env={
                **os.environ,
                "FLODNI_USENET_ENABLED": "1",
                "LINK_ROOT": str(links),
                "PORT": str(port),
            },
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        ) as process:
            try:
                self.assertTrue(select.select([process.stdout], [], [], 5)[0])
                yield process, port, process.stdout.readline().strip()
            finally:
                process.terminate()
                process.wait(timeout=5)

    def assert_healthy(self, port):
        with contextlib.closing(
            http.client.HTTPConnection("127.0.0.1", port, timeout=3)
        ) as conn:
            conn.request("GET", "/health")
            with conn.getresponse() as reply:
                self.assertEqual((reply.status, reply.read()), (200, b"ok"))

    def test_second_writer_refused_after_replacements_until_owner_exits(self):
        (self.root / "cloud-bridge-password").write_text("synthetic")
        (self.root / "cloud-bridge-usenet-key").write_text("a" * 32)
        journals = (self.root / "torrents.json", self.root / "usenet.json")
        for path in journals:
            path.write_text("{}")
        other_links = self.root / "other-links"
        with (
            journals[0].open() as old_torrents,
            journals[1].open() as old_usenet,
            self.bridge_process(self.bridge.LINK_ROOT) as (_, port, message),
        ):
            self.assertIn(f"Bridge listening on port {port}", message)
            self.assert_healthy(port)
            for path, old in zip(journals, (old_torrents, old_usenet), strict=True):
                self.assertNotEqual(path.stat().st_ino, os.fstat(old.fileno()).st_ino)

            def snapshot():
                return [(path.stat().st_ino, path.read_bytes()) for path in journals]

            before = snapshot()
            with self.bridge_process(other_links) as (second, other_port, error):
                self.assertNotEqual(port, other_port)
                self.assertEqual(error, "Bridge state directory already in use")
                self.assertEqual(second.wait(timeout=5), 1)
            self.assertFalse(other_links.exists())
            self.assertEqual(snapshot(), before)
            self.assert_healthy(port)
            with patch.object(self.bridge, "check_running_usenet", return_value=True):
                self.bridge.main(["--check-usenet"])
        with self.bridge_process(other_links) as (_, port, message):
            self.assertIn(f"Bridge listening on port {port}", message)
            self.assert_healthy(port)
            self.assertTrue((other_links / "sonarr-cloud").is_dir())

    def test_writer_stays_locked_during_server_unwind(self):
        (self.root / "cloud-bridge-password").write_text("synthetic")
        (self.root / "cloud-bridge-usenet-key").write_text("a" * 32)
        # Hold a real daemon writer across main() unwinding. The parent
        # releases it only after a competing process tries to acquire state.
        run = """
import sys, threading
bridge.log = lambda message: None
def write():
    sys.stdin.readline()
    store = bridge.Bridge.store
    key = "a" * 40
    with store.lock:
        store.persist(key, {"hash": key, "category": "sonarr-cloud", "state": "metaDL", "name": "Synthetic"})
writer = threading.Thread(target=write, daemon=True)
def interrupt(self):
    writer.start()
    raise KeyboardInterrupt
server.serve_forever = interrupt
try:
    bridge.main([])
except KeyboardInterrupt:
    print("unwound", flush=True)
    writer.join(15)
"""
        other_links = self.root / "other-links"
        with self.bridge_process(self.bridge.LINK_ROOT, run=run) as (first, _, message):
            self.assertEqual(message, "unwound")
            with self.bridge_process(other_links) as (second, _, error):
                self.assertEqual(error, "Bridge state directory already in use")
                self.assertEqual(second.wait(timeout=5), 1)
            self.assertFalse(other_links.exists())
            first.stdin.write("\n")
            first.stdin.flush()
            self.assertEqual(first.wait(timeout=5), 0)
            rows = json.loads((self.root / "torrents.json").read_text())
            self.assertIn("a" * 40, rows)

    def test_state_directory_symlink_refused_before_staging_or_journals(self):
        alias = self.root / "alias"
        alias.symlink_to(self.root, target_is_directory=True)
        with (
            patch.object(self.bridge, "STATE_DIR", alias),
            self.assertRaisesRegex(SystemExit, "^Bridge state lock unavailable$"),
        ):
            self.bridge.main([])
        self.assertFalse(self.bridge.LINK_ROOT.exists())
        self.assertFalse((self.root / "torrents.json").exists())

    def test_failed_checks_and_unknown_cli_arguments_have_sanitized_errors(self):
        bridge = self.bridge
        for args, message in (
            (["--unknown"], "Usage:"),
            (["--check-usenet"], "Running Usenet bridge"),
            (["--check-usenet", "--require-archive-key"], "Running Usenet bridge"),
        ):
            with self.subTest(args=args), self.assertRaisesRegex(SystemExit, message):
                bridge.main(args)
        with patch("builtins.print") as output:
            bridge.main(["--help"])
            self.assertIn("--check-usenet", output.call_args.args[0])
            bridge.main(["--version"])
            self.assertTrue(output.call_args.args[0])

    def test_boot_fails_closed_for_corrupt_state_missing_password_and_listener(self):
        bridge = self.bridge
        torrent_state = self.root / "torrents.json"
        password = self.root / "cloud-bridge-password"
        torrent_state.write_bytes(b'{"truncated":')
        with self.assertRaisesRegex(SystemExit, "Bridge torrent state unavailable"):
            bridge.main([])
        self.assertEqual(torrent_state.read_bytes(), b'{"truncated":')
        torrent_state.unlink()
        with self.assertRaisesRegex(SystemExit, "Bridge password unavailable"):
            bridge.main([])
        password.write_text("\n")
        with self.assertRaisesRegex(SystemExit, "Empty bridge password"):
            bridge.main([])
        password.write_text("synthetic")
        with (
            patch.object(bridge, "BridgeServer", side_effect=OSError("private detail")),
            self.assertRaisesRegex(SystemExit, "^Bridge listener unavailable$"),
        ):
            bridge.main([])
        with (
            patch.object(bridge, "BridgeServer") as server,
            patch.object(bridge.fcntl, "flock", wraps=bridge.fcntl.flock) as lock,
        ):
            bridge.main([])
            # This successful startup is in the test runner itself.
            self.addCleanup(os.close, lock.call_args.args[0])
        server.return_value.serve_forever.assert_called_once_with()


class FilingBoundaries(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.bridge.LINK_ROOT.mkdir()
        self.stage = self.bridge.LINK_ROOT / "radarr-cloud"
        self.stage.mkdir()
        self.store = self.bridge.Store(self.root / "torrents.json")
        self.info_hash = "b" * 40

    def test_torrent_cleanup_only_removes_matching_links_from_its_category(self):
        bridge = self.bridge
        folder = self.stage / "owned"
        folder.mkdir()
        safe = folder / "safe.mkv"
        safe.symlink_to("/cloud/virtual/movies/safe.mkv")
        real = folder / "real.mkv"
        real.write_bytes(b"untouched")
        outside = folder / "outside.mkv"
        outside.symlink_to("/outside/outside.mkv")
        traversal = folder / "traversal.mkv"
        traversal.symlink_to("/cloud/virtual/../traversal.mkv")
        job = {
            "category": "radarr-cloud",
            "files": [
                {"name": name}
                for name in (
                    "safe.mkv",
                    "real.mkv",
                    "../outside.mkv",
                    "outside.mkv",
                    "traversal.mkv",
                )
            ],
        }
        bridge.unlink_torrent_folder({**job, "category": "invalid"}, folder)
        bridge.unlink_torrent_folder(job, self.stage / "..")
        bridge.unlink_torrent_folder(job, self.root / "out-of-category")
        self.assertTrue(safe.is_symlink())
        bridge.unlink_torrent_folder(job, folder)
        self.assertFalse(safe.is_symlink())
        self.assertEqual(real.read_bytes(), b"untouched")
        self.assertTrue(outside.is_symlink())
        self.assertTrue(traversal.is_symlink())
        with self.assertRaises(ValueError), bridge.staging_category("invalid"):
            self.fail("unexpected staging access")

    def test_torrent_removal_with_a_symlinked_folder_leaves_destination_untouched(self):
        bridge = self.bridge
        job = self.pending_job(self.store, self.info_hash, "Synthetic", "radarr-cloud")
        self.store.complete(job, [{"fuse_path": "movies/safe.mkv", "size": 1}])
        folder = Path(self.store.get(self.info_hash)["content_path"])
        displaced = self.root / "displaced"
        folder.rename(displaced)
        folder.symlink_to(displaced)
        self.store.remove(self.info_hash, delete_files=True)
        self.assertIsNone(self.store.get(self.info_hash))
        self.assertTrue((displaced / "safe.mkv").is_symlink())
        self.assertIn("cleanup incomplete", bridge.log.call_args.args[0])

    def test_long_unicode_job_title_stages_and_rollback_preserves_replaced_link(self):
        bridge = self.bridge
        job = self.pending_job(self.store, self.info_hash, "界" * 200, "radarr-cloud")
        folder = None
        with (
            self.assertRaisesRegex(OSError, "fixture rollback"),
            bridge.stage_torrent(job, ["movies/sample.mkv"]) as staged,
        ):
            self.assertLessEqual(len(staged.name.encode()), 255)
            self.assertEqual(len(staged.name.rsplit(".", 1)[0]), 66)
            link = staged / "sample.mkv"
            self.assertTrue(link.is_symlink())
            link.unlink()
            link.symlink_to("/outside/unrelated")
            folder = staged
            raise OSError("fixture rollback")
        self.assertEqual(os.readlink(folder / "sample.mkv"), "/outside/unrelated")

    def test_torrent_failures_are_reported_without_upstream_messages(self):
        bridge = self.bridge
        for upstream, library_error, expected in (
            (
                urllib.error.HTTPError(
                    "http://fixture.invalid", 503, "private fixture", None, None
                ),
                None,
                "upstream HTTP 503",
            ),
            ({}, None, "filing or staging failed"),
            (None, LookupError("private fixture"), "grab history unavailable"),
        ):
            with self.subTest(expected=expected):
                job = self.pending_job(
                    self.store, self.info_hash, "Synthetic", "radarr-cloud"
                )
                options = (
                    {"side_effect": upstream}
                    if isinstance(upstream, Exception)
                    else {"return_value": upstream}
                )
                with (
                    patch.object(bridge, "request", **options),
                    patch.object(
                        bridge,
                        "library_request",
                        return_value={},
                        side_effect=library_error,
                    ),
                ):
                    bridge.file_torrent(self.store, job, None, "magnet:?xt=fixture")
                current = self.store.get(self.info_hash)
                self.assertEqual(
                    (current["state"], current["message"]), ("error", expected)
                )
                self.assertEqual(list(self.stage.iterdir()), [])


class AdmissionBoundaries(LocalBridgeTest):
    def test_invalid_upload_shapes_and_saturated_slots_do_not_admit_nzbs(self):
        bridge = self.bridge
        key = "a" * 32
        backend = bridge.Usenet(key)
        headers = {"Content-Type": "multipart/form-data; boundary=fixture"}
        body = (
            b'--fixture\r\nContent-Disposition: form-data; name="name"; filename="synthetic.nzb"'
            b"\r\n\r\n<nzb/>\r\n--fixture--\r\n"
        )

        def upload(raw, length):
            handler = SimpleNamespace(
                usenet=backend,
                headers={**headers, "Content-Length": str(length)},
                connection=MagicMock(),
                rfile=io.BytesIO(raw),
                reply=lambda payload, status=200: (status, payload),
            )
            return bridge.Bridge.sab(
                handler,
                "POST",
                {"mode": "addfile", "apikey": key, "cat": "sonarr-usenet"},
            )[0]

        with patch.object(bridge, "usenet_ready", return_value=True):
            for raw, length, status in (
                (b"", 0, 413),
                (b"", bridge.NZB_LIMIT + 65537, 413),
                (body, len(body) + 1, 400),
                (body.replace(b'name="name"', b'name="abcd"'), len(body), 400),
                (b"no multipart framing", 20, 400),
            ):
                with self.subTest(status=status, length=length):
                    self.assertEqual(upload(raw, length), status)
            for semaphore in (backend.uploads, backend.slots):
                for _ in range(2):
                    self.assertTrue(semaphore.acquire(blocking=False))
                try:
                    self.assertEqual(upload(body, len(body)), 503)
                finally:
                    semaphore.release()
                    semaphore.release()
        self.assertEqual(backend.jobs, {})
        self.assertEqual((self.root / "usenet.json").read_bytes(), b"{}")
