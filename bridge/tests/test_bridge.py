"""Bridge protocol tests with synthetic releases, local listeners and temporary storage."""

import base64
import hashlib
import importlib.util
import json
import os
import subprocess
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest.mock import patch

BRIDGE_DIR = Path(__file__).resolve().parents[1]
FLODNI_FIXTURE_TOKEN = "synthetic-bridge-bearer"
ORIGINAL_TRACKER = "https://tracker.example.invalid/ann"
EXTRA_TRACKERS = (
    "udp://one.example.invalid:1/announce",
    "udp://two.example.invalid:2/announce",
)


def synthetic_torrent(private_entry=b""):
    tracker = ORIGINAL_TRACKER.encode()
    info = (
        b"d6:lengthi10e4:name9:Film.202012:piece lengthi16384e6:pieces20:"
        + b"\x00" * 20
        + private_entry
        + b"e"
    )
    torrent = (
        b"d8:announce"
        + str(len(tracker)).encode()
        + b":"
        + tracker
        + b"4:info"
        + info
        + b"e"
    )
    return torrent, hashlib.sha1(info).hexdigest()


class LocalBridgeTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = root = Path(tmp.name)
        env = patch.dict(
            os.environ,
            {
                "STATE_DIR": str(root),
                "KEY_DIR": str(root),
                "LINK_ROOT": str(root / "links"),
                "CLOUD_ROOT": "/cloud/virtual",
                "FLODNI_TOKEN_FILE": str(root / "flodni-token"),
                "FLODNI_URL": "http://127.0.0.1:1",
                "GOSTORM_URL": "http://127.0.0.1:1",
                "RADARR_URL": "http://127.0.0.1:1",
                "SONARR_URL": "http://127.0.0.1:1",
            },
            clear=True,
        )
        env.start()
        self.addCleanup(env.stop)
        self.bridge = self.load_bridge()

    def load_bridge(self):
        spec = importlib.util.spec_from_file_location(
            "flodni_bridge_fixture", BRIDGE_DIR / "flodni_bridge.py"
        )
        bridge = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(bridge)
        report = patch.object(bridge, "log")
        report.start()
        self.addCleanup(report.stop)
        return bridge

    @staticmethod
    def pending_job(store, info_hash, name, category):
        """Install one job for tests that exercise the filing worker directly."""
        job = store.new_job(info_hash, name, category)
        with store.lock:
            store.persist(info_hash, job)
        return job

    def serve(self, handler):
        server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        self.addCleanup(server.server_close)
        worker = threading.Thread(target=server.serve_forever, args=(0.02,))
        worker.start()
        self.addCleanup(worker.join)
        self.addCleanup(server.shutdown)
        return f"http://127.0.0.1:{server.server_port}"


class UsenetBridgeChecks(LocalBridgeTest):
    key = "a" * 32
    category = "radarr-usenet"
    nzb = b"<nzb>synthetic-article-body</nzb>"
    prefix = "usenet/" + "f" * 64 + "/"

    def setUp(self):
        super().setUp()
        root = self.root
        b = self.bridge
        b.LINK_ROOT.mkdir()
        (root / "cloud-bridge-usenet-key").write_text(self.key + "\n")
        with patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "1"}):
            b.Bridge.usenet = b.Usenet.from_env()
        self.state = root / "usenet.json"
        self.url = self.serve(b.Bridge) + "/api?"
        self.start = threading.Event()
        self.finish = threading.Event()
        self.addCleanup(self.finish.set)
        self.finish.set()
        self.calls = []
        self.answer = {
            "id": "f" * 64,
            "files": [{"path": self.prefix + "sample.mkv", "size": 20}],
        }
        self.readiness = b.usenet_ready
        b.usenet_ready = lambda: True
        self.transport = b.submit_nzb
        b.submit_nzb = self.submit

    def submit(self, data):
        self.calls.append(data)
        self.start.set()
        if not self.finish.wait(3):
            raise TimeoutError
        return self.answer

    def call(self, mode, body=None, **params):
        query = urllib.parse.urlencode({"mode": mode, "apikey": self.key, **params})
        req = urllib.request.Request(self.url + query, data=body)
        if body:
            req.add_header("Content-Type", "multipart/form-data; boundary=example")
        try:
            with urllib.request.urlopen(req, timeout=5) as reply:
                return json.load(reply)
        except urllib.error.HTTPError as error:
            with error:
                return error.code

    def add(self, category=category, nzb=nzb):
        body = (
            b'--example\r\nContent-Disposition: form-data; name="name"; filename="Example.2026.1080p.nzb"\r\n'
            b"Content-Type: application/x-nzb\r\n\r\n" + nzb + b"\r\n--example--\r\n"
        )
        return self.call("addfile", body, cat=category)

    def queue(self, category=category):
        return self.call("queue", category=category)["queue"]["slots"]

    def history(self, category=category):
        deadline = time.monotonic() + 3
        while any(item["status"] == "Queued" for item in self.queue(category)):
            if time.monotonic() > deadline:
                self.fail("Usenet job did not finish")
            time.sleep(0.01)
        return self.call("history", category=category)["history"]["slots"]

    def test_unavailable_usenet_keeps_queue_and_history_but_refuses_setup_and_upload(
        self,
    ):
        uid = self.add()["nzo_ids"][0]
        self.assertEqual(self.history()[0]["nzo_id"], uid)
        self.bridge.usenet_ready = lambda: False
        for mode in ("version", "get_config", "fullstatus"):
            self.assertEqual(self.call(mode), 503)
        self.assertEqual(self.add(), 503)
        self.assertEqual(self.queue(), [])
        self.assertEqual(self.history()[0]["nzo_id"], uid)
        self.assertEqual(self.calls, [self.nzb])

    def test_capability_probe_checks_auth_limits_and_degraded_status(self):
        status = {
            "enabled": True,
            "ready": True,
            "degraded": False,
            "connections": 4,
            "catalog": {
                "used_bytes": 1,
                "limit_bytes": 128,
                "releases": 1,
                "invalid": 0,
            },
        }
        requests = []

        class Flodni(BaseHTTPRequestHandler):
            code = 200
            value = status

            def do_GET(self):
                requests.append((self.path, self.headers.get("Authorization")))
                self.send_response(self.code)
                self.end_headers()
                self.wfile.write(json.dumps(self.value).encode())

            def log_message(self, *_):
                pass

        b = self.bridge
        b.FLODNI_URL = self.serve(Flodni)
        self.assertFalse(self.readiness())
        self.assertEqual(requests, [])
        env = {
            "FLODNI_USENET_ENABLED": "1",
            "FLODNI_USENET_CONNECTIONS": "4",
            "FLODNI_USENET_CATALOG_QUOTA_BYTES": "128",
        }
        with patch.dict(os.environ, env):
            self.assertFalse(self.readiness())
            self.assertEqual(requests, [])
            (b.KEY_DIR / "flodni-token").write_text("fixture-bearer")
            with patch.object(b, "FLODNI_TOKEN_FILE", b.KEY_DIR / "flodni-token"):
                self.assertTrue(self.readiness())
                self.assertEqual(
                    requests[-1], ("/api/library/nzb/status", "Bearer fixture-bearer")
                )
                for value in (
                    status | {"enabled": False},
                    status | {"degraded": True},
                    status | {"ready": False},
                    status | {"connections": 5},
                    status | {"catalog": status["catalog"] | {"used_bytes": 128}},
                    status | {"catalog": status["catalog"] | {"limit_bytes": 256}},
                ):
                    Flodni.value = value
                    self.assertFalse(self.readiness())
                for limit in (2, 8, 12):
                    with patch.dict(
                        os.environ, {"FLODNI_USENET_CONNECTIONS": str(limit)}
                    ):
                        Flodni.value = status | {"connections": limit}
                        self.assertTrue(self.readiness())
                with patch.dict(os.environ, {"FLODNI_USENET_CONNECTIONS": "12"}):
                    for reported in (4, "12", 12.0, True):
                        Flodni.value = status | {"connections": reported}
                        self.assertFalse(self.readiness())
                request_count = len(requests)
                for limit in (9, 10, 11, 13):
                    with patch.dict(
                        os.environ, {"FLODNI_USENET_CONNECTIONS": str(limit)}
                    ):
                        Flodni.value = status | {"connections": limit}
                        self.assertFalse(self.readiness())
                self.assertEqual(len(requests), request_count)
                ready_key = status | {"archive_key_ready": True}
                locked = status | {
                    "archive_key_ready": False,
                    "degraded": True,
                    "reason": "archive_catalog_locked",
                    "catalog": status["catalog"] | {"locked": 1},
                }
                with patch.dict(
                    os.environ, {"FLODNI_USENET_ARCHIVE_KEY_REQUIRED": "1"}
                ):
                    for value in (
                        ready_key,
                        ready_key | {"catalog": status["catalog"] | {"locked": 0}},
                    ):
                        Flodni.value = value
                        self.assertTrue(self.readiness())
                    for value in (
                        status,
                        ready_key | {"archive_key_ready": 1},
                        ready_key | {"catalog": status["catalog"] | {"locked": False}},
                        ready_key | {"catalog": status["catalog"] | {"locked": "0"}},
                        ready_key | {"catalog": status["catalog"] | {"locked": 1}},
                        ready_key | {"catalog": []},
                        ready_key | {"reason": "archive_key_unavailable"},
                        ready_key | {"degraded": True},
                        locked,
                    ):
                        Flodni.value = value
                        self.assertFalse(self.readiness())
                Flodni.value = locked
                self.assertFalse(
                    self.readiness()
                )  # Opting out does not bypass degraded admission.
                Flodni.value = status
                Flodni.code = 404
                self.assertFalse(self.readiness())

    def test_usenet_catalog_quota_requires_matching_limit_and_free_space(self):
        quota = "FLODNI_USENET_CATALOG_QUOTA_BYTES"
        env = {"FLODNI_USENET_ENABLED": "1", "FLODNI_USENET_CONNECTIONS": "4"}
        b = self.bridge
        b.FLODNI_URL = "http://fixture.invalid"
        with (
            patch.dict(os.environ, env),
            patch.object(b, "flodni_auth", return_value={"Authorization": "fixture"}),
            patch.object(b.http.client, "HTTPConnection") as client,
        ):
            reply = client.return_value.getresponse.return_value.__enter__.return_value
            reply.status = 200

            def ready(limit, used):
                reply.read.return_value = json.dumps(
                    {
                        "enabled": True,
                        "ready": True,
                        "degraded": False,
                        "connections": 4,
                        "catalog": {
                            "limit_bytes": limit,
                            "used_bytes": used,
                            "releases": 1,
                            "invalid": 0,
                        },
                    }
                ).encode()
                return self.readiness()

            maximum = 2147483648
            for limit in (1, 128 << 20, 512 << 20, (512 << 20) + 1, maximum):
                with self.subTest(limit=limit):
                    os.environ[quota] = str(limit)
                    self.assertTrue(ready(limit, limit - 1))
                    self.assertFalse(ready(limit, limit))
            os.environ[quota] = str(maximum)
            for reported in (maximum - 1, str(maximum), float(maximum), True):
                self.assertFalse(ready(reported, 0))
            for used in (-1, maximum + 1, "0", 0.0, False):
                self.assertFalse(ready(maximum, used))
            client.reset_mock()
            for invalid in ("", "2GiB", "-1", "0", str(maximum + 1)):
                os.environ[quota] = invalid
                self.assertFalse(ready(maximum + 1, 0))
            del os.environ[quota]
            self.assertFalse(ready(maximum, 0))
            client.assert_not_called()

    def test_sab_journal_full_refuses_without_submitting_or_losing_capacity(self):
        backend = self.bridge.Bridge.usenet
        with patch.object(self.bridge, "AUDIT_MAX_BYTES", 2):
            self.assertEqual(self.add(), 500)
            self.assertEqual(self.state.read_bytes(), b"{}")
            self.assertEqual(backend.jobs, {})
            self.assertEqual(backend.activity.values["slots_active"], 0)
            self.assertEqual(backend.activity.values["refusals"], 1)
            self.assertEqual(self.calls, [])
        self.assertTrue(self.add()["status"])
        self.assertEqual(self.history()[0]["status"], "Completed")
        self.assertEqual(self.calls, [self.nzb])

    def test_bad_optional_startup_preserves_journal_staging_and_torrent_listener(self):
        uid = self.add()["nzo_ids"][0]
        (completed,) = self.history()
        stage_link = Path(completed["storage"]) / "sample.mkv"
        journal = json.loads(self.state.read_text())
        journal[uid]["status"] = "Queued"
        malformed = json.dumps(journal | {"invalid-record": {"private": "do-not-log"}})
        self.state.write_text(malformed)
        bridge = self.bridge
        bridge.Bridge.password = "synthetic-torrent-password"
        bridge.Bridge.store = bridge.Store(bridge.STATE_DIR / "torrents.json")
        key_file = bridge.KEY_DIR / "cloud-bridge-usenet-key"
        category = bridge.LINK_ROOT / "sonarr-usenet"
        with (
            patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "1"}),
            patch.object(bridge, "log") as report,
        ):
            self.state.write_text(malformed)
            bridge.Bridge.usenet = bridge.Usenet.from_env()
            self.assertIsNone(bridge.Bridge.usenet)
            self.assertEqual(self.state.read_text(), malformed)
            self.assertTrue(stage_link.is_symlink())
            self.assertEqual(self.call("version"), 503)
            self.assertEqual(self.call("queue"), 503)
            self.assertIn("private job journal", report.call_args.args[0])
            self.assertNotIn("do-not-log", report.call_args.args[0])

            key_file.write_text("invalid-secret-value")
            self.assertIsNone(bridge.Usenet.from_env())
            self.assertIn("private SAB key", report.call_args.args[0])
            self.assertNotIn("invalid-secret-value", report.call_args.args[0])
            key_file.write_text(self.key)

            # A corrupt journal now fails before staging is prepared.
            self.state.write_text(json.dumps(journal))
            category.rmdir()
            category.symlink_to(
                bridge.LINK_ROOT / self.category, target_is_directory=True
            )
            self.assertIsNone(bridge.Usenet.from_env())
            self.assertIn("category folders", report.call_args.args[0])
            self.assertTrue(category.is_symlink())
        origin = self.url.removesuffix("/api?")
        with urllib.request.urlopen(origin + "/health", timeout=5) as reply:
            self.assertEqual(reply.read(), b"ok")
        request = urllib.request.Request(
            origin + "/api/v2/auth/login",
            data=b"password=synthetic-torrent-password",
            headers={"Content-Type": "application/x-www-form-urlencoded"},
        )
        with urllib.request.urlopen(request, timeout=5) as response:
            cookie = response.headers["Set-Cookie"].split(";", 1)[0]
        req = urllib.request.Request(
            origin + "/api/v2/app/version", headers={"Cookie": cookie}
        )
        with urllib.request.urlopen(req, timeout=5) as reply:
            self.assertEqual(reply.read().decode(), bridge.APP_VERSION)

    def test_post_check_uses_running_authenticated_sab_gate(self):
        bridge = self.bridge
        port = urllib.parse.urlsplit(self.url).port
        with (
            patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "1"}),
            patch.object(bridge, "PORT", port),
        ):
            self.assertTrue(bridge.check_running_usenet())
            bridge.usenet_ready = lambda: False
            self.assertFalse(bridge.check_running_usenet())
            bridge.usenet_ready = lambda: True
            key_file = bridge.KEY_DIR / "cloud-bridge-usenet-key"
            key_file.write_text("b" * 32)
            self.assertFalse(bridge.check_running_usenet())
            key_file.write_text(self.key)
            bridge.Bridge.usenet = None
            self.assertFalse(bridge.check_running_usenet())
            self.assertFalse(self.calls)

    def filing_transport(self):
        requests = []
        answer = self.answer

        class Flodni(BaseHTTPRequestHandler):
            status = 201
            reasons = ()
            details = ()

            def do_POST(self):
                requests.append(
                    (
                        self.path,
                        self.headers["Authorization"],
                        self.rfile.read(int(self.headers["Content-Length"])),
                    )
                )
                self.send_response(self.status, "synthetic-private-upstream-phrase")
                for code in self.reasons:
                    self.send_header("X-Flodni-NZB-Reason", code)
                for detail in self.details:
                    self.send_header("X-Flodni-NZB-Detail", detail)
                self.end_headers()
                body = (
                    json.dumps(answer).encode()
                    if self.status == 201
                    else b"synthetic-private-upstream-body"
                )
                self.wfile.write(body)

            def log_message(self, fmt, *args):
                pass

        b = self.bridge
        b.submit_nzb = self.transport
        b.FLODNI_TOKEN_FILE = b.KEY_DIR / "flodni-token"
        b.FLODNI_TOKEN_FILE.write_text(FLODNI_FIXTURE_TOKEN)
        b.FLODNI_URL = self.serve(Flodni)
        return Flodni, requests

    def test_authenticated_filing_transport(self):
        flodni, requests = self.filing_transport()
        self.add()
        self.assertEqual(self.history()[0]["status"], "Completed")
        self.assertEqual(
            requests,
            [("/api/library/nzb", "Bearer " + FLODNI_FIXTURE_TOKEN, self.nzb)],
        )
        for status, reason in (
            (401, "nzb_invalid"),
            (403, "nzb_body_unreadable"),
            (409, "archive_span"),
            (429, "article_missing"),
            (502, "article_invalid"),
            (504, "article_unconfirmed"),
            (507, "nzb_too_large"),
        ):
            with self.subTest(status=status):
                flodni.status = status
                flodni.reasons = (reason,)
                uid = self.add(nzb=f"later-{status}".encode())["nzo_ids"][0]
                self.assertEqual(len(self.history()), 1)
                self.assertEqual(self.queue()[0]["nzo_id"], uid)
                self.assertEqual(self.queue()[0]["status"], "Paused")

    def test_rejection_transport_uses_only_status_matched_reasons(self):
        flodni, _ = self.filing_transport()
        cases = (
            (400, ("nzb_invalid",), "nzb_invalid"),
            (400, ("nzb_body_unreadable",), "nzb_body_unreadable"),
            (400, ("nzb_segment_gap",), "nzb_segment_gap"),
            (400, ("manifest_layout",), "manifest_layout"),
            (413, ("nzb_too_large",), "nzb_too_large"),
            (422, ("nzb_subject_unsupported",), "nzb_subject_unsupported"),
            (422, ("nzb_no_supported_video",), "nzb_no_supported_video"),
            (422, ("nzb_password_layout",), "nzb_password_layout"),
            (422, ("nzb_mixed_layout",), "nzb_mixed_layout"),
            (422, ("nzb_archive_volumes",), "nzb_archive_volumes"),
            (422, ("boundary_geometry",), "boundary_geometry"),
            (422, ("boundary_video_signature",), "boundary_video_signature"),
            (422, ("plaintext_video_unverified",), "plaintext_video_unverified"),
            (422, ("archive_header",), "archive_header"),
            (422, ("archive_member",), "archive_member"),
            (422, ("archive_compression",), "archive_compression"),
            (422, ("archive_span",), "archive_span"),
            (422, ("archive_tail",), "archive_tail"),
            (422, ("archive_encryption",), "archive_encryption"),
            (422, ("archive_password_unavailable",), "archive_password_unavailable"),
            (422, ("archive_password_unverified",), "archive_password_unverified"),
            (422, ("archive_kdf_limit",), "archive_kdf_limit"),
            (422, ("article_missing",), "article_missing"),
            (400, (), "unspecified"),
            (413, (), "unspecified"),
            (422, (), "unspecified"),
            (400, ("nzb_too_large",), "unspecified"),
            (413, ("nzb_invalid",), "unspecified"),
            (422, ("nzb_invalid",), "unspecified"),
            (422, ("article_unconfirmed",), "unspecified"),
            (422, ("article_invalid",), "unspecified"),
            (422, ("ARCHIVE_MEMBER",), "unspecified"),
            (422, ("synthetic-private-upstream-header",), "unspecified"),
            (422, ("archive_member", "archive_member"), "unspecified"),
            (
                422,
                ("archive_member", "synthetic-private-upstream-header"),
                "unspecified",
            ),
            (422, ("archive_member, archive_header",), "unspecified"),
        )
        for index, (status, headers, code) in enumerate(cases):
            with self.subTest(status=status, headers=headers):
                flodni.status = status
                flodni.reasons = headers
                with patch.object(self.bridge, "log") as report:
                    uid = self.add("sonarr-usenet", self.nzb + bytes([index]))[
                        "nzo_ids"
                    ][0]
                    failure = self.history("sonarr-usenet")[0]
                self.assertEqual(failure["nzo_id"], uid)
                self.assertEqual(failure["status"], "Failed")
                self.assertEqual(failure["storage"], "")
                message = failure["fail_message"]
                self.assertTrue(message.endswith(f"(Flodni HTTP {status}, {code})"))
                self.assertNotIn("synthetic-private", message)
                self.assertNotIn("synthetic-article-body", message)
                self.assertNotIn(failure["name"], message)
                self.assertNotIn(uid, message)
                report.assert_called_once_with(
                    f"Usenet NZB rejected status={status} reason={code}"
                )
                self.assertEqual(
                    json.loads(self.state.read_text())[uid]["fail_message"],
                    "invalid or unsupported NZB",
                )
        self.assertEqual(self.queue("sonarr-usenet"), [])

    def test_rejection_details_require_one_matching_parent_and_status(self):
        flodni, _ = self.filing_transport()
        archive = "archive_header"
        video = "nzb_no_supported_video"
        cases = [
            (422, (parent,), (detail,), parent, detail)
            for parent, details in (
                (
                    archive,
                    (
                        "signature",
                        "truncated",
                        "checksum",
                        "unsupported_flags",
                        "volume_mismatch",
                    ),
                ),
                (
                    video,
                    (
                        "samples_only",
                        "sidecars_only",
                        "unknown_suffix",
                        "opaque_or_ambiguous",
                    ),
                ),
            )
            for detail in details
        ]
        cases.extend(
            [
                (422, (video,), ("signature",), video, ""),
                (422, (archive,), ("sidecars_only",), archive, ""),
                (422, (archive,), ("checksum", "checksum"), archive, ""),
                (422, (archive,), ("checksum, truncated",), archive, ""),
                (422, (archive,), ("synthetic-private-upstream-detail",), archive, ""),
                (422, ("article_missing",), ("truncated",), "article_missing", ""),
                (422, (), ("truncated",), "unspecified", ""),
                (422, (archive, archive), ("truncated",), "unspecified", ""),
                (400, (archive,), ("truncated",), "unspecified", ""),
            ]
        )
        for i, (status, parents, details, reason, detail) in enumerate(cases):
            with self.subTest(parents=parents, details=details):
                flodni.status, flodni.reasons, flodni.details = status, parents, details
                with patch.object(self.bridge, "log") as report:
                    uid = self.add(nzb=self.nzb + bytes([i]))["nzo_ids"][0]
                    failure = self.history()[0]
                self.assertEqual(failure["nzo_id"], uid)
                self.assertEqual(failure["status"], "Failed")
                message = failure["fail_message"]
                self.assertNotIn("synthetic-private", message)
                suffix = f", {detail}" if detail else ""
                self.assertTrue(
                    message.endswith(f"(Flodni HTTP {status}, {reason}{suffix})"),
                    message,
                )
                log_detail = f" detail={detail}" if detail else ""
                report.assert_called_once_with(
                    f"Usenet NZB rejected status={status} reason={reason}{log_detail}"
                )
                self.assertEqual(
                    json.loads(self.state.read_text())[uid]["fail_message"],
                    "invalid or unsupported NZB",
                )

    def test_rejection_remains_failed_when_log_is_unavailable(self):
        flodni, _ = self.filing_transport()
        flodni.status = 400
        flodni.reasons = ("nzb_segment_gap",)
        with patch.object(self.bridge, "log", side_effect=BrokenPipeError):
            uid = self.add()["nzo_ids"][0]
            failures = self.history()
        self.assertEqual(len(failures), 1)
        self.assertEqual(failures[0]["status"], "Failed")
        self.assertEqual(
            failures[0]["fail_message"],
            "NZB segment numbering has a gap (Flodni HTTP 400, nzb_segment_gap)",
        )
        self.assertEqual(json.loads(self.state.read_text())[uid]["status"], "Failed")

    def test_rejection_reason_survives_removal_rollback_and_clears_after_removal(self):
        flodni, _ = self.filing_transport()
        flodni.status = 422
        flodni.reasons = ("archive_compression",)
        uid = self.add()["nzo_ids"][0]
        (failure,) = self.history()
        self.assertEqual(
            failure["fail_message"],
            "Archive compression is unsupported (Flodni HTTP 422, archive_compression)",
        )
        backend = self.bridge.Bridge.usenet
        saved = self.state.read_bytes()
        restarted = self.bridge.Usenet(self.key)
        self.assertEqual(self.state.read_bytes(), saved)
        self.assertEqual(
            restarted.poll("history", {})["history"]["slots"][0]["fail_message"],
            "invalid or unsupported NZB",
        )
        with patch.object(backend, "save", side_effect=OSError("no space")):
            self.assertEqual(self.call("history", name="delete", value=uid), 500)
        self.assertEqual(self.state.read_bytes(), saved)
        self.assertEqual(self.history(), [failure])
        self.assertTrue(self.call("history", name="delete", value=uid)["status"])
        self.assertEqual(self.history(), [])
        self.assertNotIn(uid, backend.rejection_messages)
        self.assertEqual(json.loads(self.state.read_text()), {})

    def test_bounded_serial_import(self):
        self.finish.clear()
        self.add()
        self.assertTrue(self.start.wait(2))
        self.add(nzb=b"second")
        self.assertEqual(self.add(nzb=b"third"), 503)
        self.assertEqual(self.calls, [self.nzb])
        activity = self.bridge.Bridge.usenet.activity
        busy = activity.snapshot()
        self.assertEqual((busy["slots_active"], busy["slots_peak"]), (2, 2))
        self.assertEqual((busy["slots_busy"], busy["refusals"]), (1, 1))
        self.assertEqual(busy["probe_count"], 0)
        self.finish.set()
        self.assertEqual(len(self.history()), 2)
        self.assertEqual(activity.snapshot()["probe_count"], 2)
        self.assertEqual(self.calls, [self.nzb, b"second"])

    def test_api_contract_and_auth(self):
        self.assertEqual(self.call("version", apikey=""), 403)
        self.assertEqual(self.call("history", apikey="wrong"), 403)
        self.assertEqual(
            self.call("addurl", name="https://nzb.example.invalid/example.nzb"), 400
        )
        self.assertEqual(self.add("radarr-cloud"), 400)
        self.assertEqual(self.calls, [])
        self.assertRegex(self.call("version")["version"], r"^4\.\d+\.\d+")
        config = self.call("get_config")["config"]
        self.assertEqual(
            {c["name"] for c in config["categories"]}, {self.category, "sonarr-usenet"}
        )
        self.assertEqual(
            self.call("fullstatus")["status"]["completedir"],
            config["misc"]["complete_dir"],
        )
        with patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "0"}):
            self.bridge.Bridge.usenet = self.bridge.Usenet.from_env()
        self.assertEqual(self.call("version"), 404)

    def test_upload_poll_import_and_delete(self):
        self.finish.clear()
        job = self.add()["nzo_ids"][0]
        self.assertTrue(self.start.wait(2))
        self.assertEqual(self.add()["nzo_ids"], [job])
        (item,) = self.call("queue", category=self.category, limit=0)["queue"]["slots"]
        self.assertEqual(
            (item["cat"], item["filename"]), (self.category, "Example.2026.1080p")
        )
        self.assertEqual(
            self.call("queue", category="sonarr-usenet")["queue"]["slots"], []
        )
        self.finish.set()
        (item,) = self.history()
        self.assertEqual(
            (item["nzo_id"], item["status"], item["bytes"]), (job, "Completed", 20)
        )
        self.assertEqual(self.add()["nzo_ids"], [job])
        self.assertEqual(self.calls, [self.nzb])
        self.assertNotEqual(self.add("sonarr-usenet")["nzo_ids"], [job])
        (other,) = self.history("sonarr-usenet")
        folder = Path(item["storage"])
        self.assertIn(item["name"], folder.name)
        link = folder / "sample.mkv"
        self.assertEqual(
            os.readlink(link), "/cloud/virtual/" + self.prefix + "sample.mkv"
        )
        for sensitive in [self.key, "synthetic-article-body", self.prefix]:
            self.assertNotIn(sensitive, self.state.read_text())
        keep = folder / "unrelated"
        keep.write_text("untouched")
        dest = self.bridge.STATE_DIR / "library" / "sample.mkv"
        result = subprocess.run(
            ["sh", str(BRIDGE_DIR / "cloud-import"), str(link), str(dest)],
            env={"PATH": os.defpath, "Radarr_TransferMode": "HardLink"},
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertIn("MoveComplete", result.stdout)
        self.call("history", name="delete", value=job, del_files=1)
        self.assertEqual(keep.read_text(), "untouched")
        self.assertEqual(
            os.readlink(dest), "/cloud/virtual/" + self.prefix + "sample.mkv"
        )
        self.assertFalse(link.is_symlink())
        self.assertEqual(self.history(), [])
        self.assertTrue((Path(other["storage"]) / link.name).is_symlink())

    def test_removal_write_failure_keeps_completed_link_across_restart(self):
        uid = self.add()["nzo_ids"][0]
        (completed,) = self.history()
        stage_link = Path(completed["storage"]) / "sample.mkv"
        bridge = self.bridge
        with patch.object(
            bridge.Bridge.usenet, "save", side_effect=OSError("no space")
        ):
            self.assertEqual(
                self.call("history", name="delete", value=uid, del_files=1), 500
            )
        self.assertTrue(stage_link.is_symlink())
        bridge.Bridge.usenet = bridge.Usenet(self.key)
        self.assertEqual(self.history(), [completed])
        self.assertTrue(stage_link.is_symlink())
        self.assertTrue(
            self.call("history", name="delete", value=uid, del_files=1)["status"]
        )
        self.assertFalse(stage_link.is_symlink())

    def test_removal_cleanup_failure_retains_the_link_without_stale_history(self):
        uid = self.add()["nzo_ids"][0]
        (completed,) = self.history()
        stage_link = Path(completed["storage"]) / "sample.mkv"
        bridge = self.bridge
        with (
            patch.object(
                bridge, "job_links", side_effect=OSError("fixture-private-value")
            ),
            patch.object(bridge, "log") as report,
        ):
            self.assertTrue(
                self.call("history", name="delete", value=uid, del_files=1)["status"]
            )
            self.assertEqual(
                report.call_args.args[0],
                "Usenet job removed; staging cleanup incomplete",
            )
        self.assertTrue(stage_link.is_symlink())
        bridge.Bridge.usenet = bridge.Usenet(self.key)
        self.assertEqual(self.history(), [])
        self.assertTrue(stage_link.is_symlink())

    def test_move_from_read_only_staging_relinks_but_library_rename_moves(self):
        def move(src, dest, app):
            result = subprocess.run(
                ["sh", str(BRIDGE_DIR / "cloud-import"), str(src), str(dest)],
                env={
                    "PATH": os.defpath,
                    "LINK_ROOT": f"{self.bridge.LINK_ROOT}//",
                    "CLOUD_ROOT": "/cloud/virtual//",
                    f"{app}_TransferMode": "Move",
                },
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertIn("MoveComplete", result.stdout)

        for app in ("Sonarr", "Radarr"):
            category = app.lower() + "-usenet"
            self.add(category)
            (item,) = self.history(category)
            src = Path(item["storage"]) / "sample.mkv"
            dest = self.bridge.STATE_DIR / "library" / app / src.name
            move(src, dest, app)
            self.assertTrue(src.is_symlink())
            self.assertEqual(os.readlink(src), os.readlink(dest))
            renamed = dest.with_name("renamed.mkv")
            move(dest, renamed, app)
            self.assertFalse(dest.is_symlink())
            self.assertEqual(os.readlink(src), os.readlink(renamed))

    def test_partial_staging_cleans_links_and_holds_until_explicit_removal(self):
        self.answer["files"].append({"path": self.prefix + "second.mkv", "size": 20})
        symlink = os.symlink

        def fail_second(target, link, **kwargs):
            if link == "second.mkv":
                raise OSError("no space")
            symlink(target, link, **kwargs)

        with patch.object(os, "symlink", side_effect=fail_second):
            old = self.add()["nzo_ids"][0]
            self.assertEqual(self.history(), [])
        self.assertEqual(list((self.bridge.LINK_ROOT / self.category).iterdir()), [])
        (held,) = self.queue()
        self.assertEqual((held["nzo_id"], held["status"]), (old, "Paused"))
        self.assertEqual(self.add()["nzo_ids"], [old])
        self.assertEqual(self.calls, [self.nzb])
        self.call("queue", name="delete", value=old, category="sonarr-usenet")
        self.assertEqual(self.add()["nzo_ids"], [old])
        self.call("queue", name="delete", value=old, del_files=0)
        new = self.add()["nzo_ids"][0]
        self.assertNotEqual(new, old)
        self.assertEqual(self.history()[0]["status"], "Completed")
        self.assertEqual(self.add()["nzo_ids"], [new])

    def test_restart_and_remove_while_filing(self):
        self.finish.clear()
        job = self.add()["nzo_ids"][0]
        self.assertTrue(self.start.wait(2))
        with patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "1"}):
            recovered = self.bridge.Usenet.from_env()
        self.assertEqual(recovered.jobs[job]["status"], "Paused")
        self.call("queue", name="delete", value=job)
        self.finish.set()
        new = self.add()["nzo_ids"][0]
        self.assertNotEqual(job, new)
        (item,) = self.history()
        self.assertEqual(item["nzo_id"], new)
        self.assertEqual(
            list((self.bridge.LINK_ROOT / self.category).iterdir()),
            [Path(item["storage"])],
        )

    def test_failure_is_sanitized_and_unsafe_paths_never_link(self):
        for i, bad in enumerate(
            [
                "../../outside",
                self.prefix + "../bad",
                self.prefix + "sub/path",
                self.prefix + "..",
            ]
        ):
            self.answer["files"] = [{"path": bad, "size": 42}]
            self.add(nzb=self.nzb + bytes([i]))
            self.assertEqual(self.history(), [])
        self.assertEqual(list((self.bridge.LINK_ROOT / self.category).iterdir()), [])
        with patch.object(
            self.bridge, "submit_nzb", side_effect=TimeoutError("secret details")
        ):
            uid = self.add(nzb=b"another")["nzo_ids"][0]
            self.assertEqual(self.history(), [])
            item = self.queue()[0]
            self.assertEqual((item["nzo_id"], item["status"]), (uid, "Paused"))
            saved = self.state.read_text()
            self.assertIn("temporary", json.loads(saved)[uid]["fail_message"])
            self.assertNotIn("secret details", saved)

    def test_completion_cannot_be_reported_if_state_save_fails(self):
        backend = self.bridge.Bridge.usenet
        save = backend.save

        def fail_complete_save():
            if any(job["status"] == "Completed" for job in backend.jobs.values()):
                raise OSError("no space")
            save()

        with patch.object(backend, "save", side_effect=fail_complete_save):
            uid = self.add()["nzo_ids"][0]
            self.assertEqual(self.history(), [])
        self.assertEqual(self.queue()[0]["status"], "Paused")
        self.assertEqual(json.loads(self.state.read_text())[uid]["status"], "Paused")
        self.assertEqual(list((self.bridge.LINK_ROOT / self.category).iterdir()), [])

    def test_usenet_stage_cleanup_never_follows_a_directory_symlink(self):
        uid = self.add()["nzo_ids"][0]
        (completed,) = self.history()
        stage = Path(completed["storage"])
        for folder in (stage, stage.parent, self.bridge.LINK_ROOT):
            with self.subTest(folder=folder.name):
                outside = self.root / f"outside-{folder.name}"
                target = outside / stage.relative_to(folder)
                target.mkdir(parents=True)
                marker = target / "sample.mkv"
                marker_target = "/cloud/virtual/" + self.prefix + "sentinel.mkv"
                marker.symlink_to(marker_target)
                original = folder.with_name(folder.name + ".saved")
                folder.rename(original)
                folder.symlink_to(outside, target_is_directory=True)
                try:
                    records = json.loads(self.state.read_text())
                    records[uid].update(
                        status="Paused",
                        bytes=0,
                        fail_message=self.bridge.USENET_TEMPORARY,
                    )
                    self.state.write_text(json.dumps(records))
                    with patch.object(self.bridge, "log") as report:
                        self.bridge.Bridge.usenet = self.bridge.Usenet(self.key)
                    self.assertTrue(marker.is_symlink())
                    self.assertEqual(os.readlink(marker), marker_target)
                    self.assertTrue(folder.is_symlink())
                    self.assertEqual(self.queue()[0]["status"], "Paused")
                    report.assert_called_once_with(
                        "Usenet held job staging cleanup unavailable",
                    )
                finally:
                    folder.unlink()
                    original.rename(folder)

    def test_restart_preserves_an_unpublished_stage_and_keeps_job_held(self):
        uid = self.add()["nzo_ids"][0]
        (completed,) = self.history()
        stage = Path(completed["storage"])
        keep = stage / "local-note"
        keep.write_text("untouched")
        records = json.loads(self.state.read_text())
        records[uid].update(status="Queued", bytes=0)
        self.state.write_text(json.dumps(records))
        for _ in range(2):
            self.bridge.Bridge.usenet = self.bridge.Usenet(self.key)
            self.assertEqual(self.history(), [])
            (held,) = self.queue()
            self.assertEqual((held["nzo_id"], held["status"]), (uid, "Paused"))
            self.assertEqual(self.add()["nzo_ids"], [uid])
            self.assertEqual(self.calls, [self.nzb])
        self.assertTrue((stage / "sample.mkv").is_symlink())
        self.assertEqual(keep.read_text(), "untouched")
        self.assertNotIn("synthetic-article-body", self.state.read_text())


class TorrentAndImportChecks(LocalBridgeTest):
    def test_upstream_redirects_never_forward_credentials(self):
        requests = []
        redirected = []

        class RedirectTarget(BaseHTTPRequestHandler):
            def do_GET(self):
                redirected.append(self.path)
                self.send_response(200)
                self.end_headers()

            def log_message(self, *_):
                pass

        location = self.serve(RedirectTarget) + "/redirected"

        class RedirectingUpstream(BaseHTTPRequestHandler):
            def do_GET(self):
                requests.append(
                    (
                        self.path,
                        self.headers.get("Authorization"),
                        self.headers.get("X-Api-Key"),
                    )
                )
                self.send_response(302)
                self.send_header("Location", location)
                self.end_headers()

            def log_message(self, *_):
                pass

        bridge = self.bridge
        bridge.FLODNI_URL = self.serve(RedirectingUpstream)
        bridge.APPS["radarr"] = bridge.FLODNI_URL + "/arr"
        bridge.FLODNI_TOKEN_FILE.write_text(FLODNI_FIXTURE_TOKEN)
        (bridge.KEY_DIR / "radarr-key").write_text("synthetic-arr-key")
        for request in (
            lambda: bridge.request(
                bridge.FLODNI_URL + "/flodni", headers=bridge.flodni_auth()
            ),
            lambda: bridge.app_get("radarr", "/arr"),
        ):
            with self.assertRaises(urllib.error.HTTPError) as caught:
                request()
            with caught.exception as error:
                self.assertEqual(error.code, 302)
        self.assertEqual(
            requests,
            [
                ("/flodni", "Bearer " + FLODNI_FIXTURE_TOKEN, None),
                ("/arr/api/v3/arr", None, "synthetic-arr-key"),
            ],
        )
        self.assertEqual(redirected, [])

    def test_virtual_root_trailing_slashes_produce_one_path_separator(self):
        with patch.dict(os.environ, {"CLOUD_ROOT": "/cloud/virtual//"}):
            bridge = self.load_bridge()
        self.assertEqual(
            bridge.link_targets(["movies/Sample.mkv"]),
            {"Sample.mkv": "/cloud/virtual/movies/Sample.mkv"},
        )

    def file_torrent(
        self, bridge, torrent, info_hash, magnet=None, seeders=None, upload_reply=None
    ):
        with tempfile.TemporaryDirectory(dir=self.root) as tmp:
            root = Path(tmp)
            (root / "links").mkdir()
            store = bridge.Store(root / "torrents.json")
            job = self.pending_job(store, info_hash, "Synthetic film", "radarr-cloud")
            reply = {"files": [{"fuse_path": "movies/synthetic.mkv", "size": 10}]}

            def upstream(url, *_args, **_kwargs):
                return upload_reply if url.endswith("/torrent/upload") else reply

            with (
                patch.object(bridge, "request", side_effect=upstream) as request,
                patch.object(bridge, "library_request", return_value={"type": "movie"}),
                patch.object(bridge, "LINK_ROOT", root / "links"),
                patch.object(bridge, "scrape_udp", return_value=seeders) as scrape,
            ):
                bridge.file_torrent(store, job, torrent, magnet)
            payloads = [call.args[1] for call in request.call_args_list]
            return store.get(info_hash), payloads, scrape.call_args_list

    def test_large_private_torrent_requires_matching_engine_upload(self):
        torrent, info_hash = synthetic_torrent(b"7:privatei1e")
        header, info = torrent.split(b"4:info", 1)
        torrent = header + b"7:comment800000:" + b"x" * 800000 + b"4:info" + info
        state, (upload, filing), scrapes = self.file_torrent(
            self.bridge, torrent, info_hash, upload_reply={"hash": info_hash}
        )
        self.assertIn(torrent, upload)
        self.assertNotIn("torrent_file", filing)
        self.assertEqual(self.trackers(filing["magnet"]), [ORIGINAL_TRACKER])
        self.assertEqual(state["state"], "stoppedUP")
        self.assertEqual(scrapes, [])
        for invalid in (None, b"not-json", [], {}, {"hash": 1}, {"hash": "f" * 40}):
            with self.subTest(upload_reply=invalid):
                state, calls, scrapes = self.file_torrent(
                    self.bridge, torrent, info_hash, upload_reply=invalid
                )
                self.assertEqual(len(calls), 1)
                self.assertIn(torrent, calls[0])
                self.assertEqual(state["state"], "error")
                self.assertEqual(
                    state["message"],
                    "GoStorm upload did not confirm the requested torrent",
                )
                self.assertNotIn("content_path", state)
                self.assertEqual(scrapes, [])

    @staticmethod
    def trackers(magnet):
        return urllib.parse.parse_qs(urllib.parse.urlsplit(magnet).query).get("tr", [])

    def test_default_public_tracker_list_is_empty(self):
        self.assertEqual(list(self.bridge.PUBLIC_TRACKERS), [])
        torrent, info_hash = synthetic_torrent(b"7:privatei0e")
        state, (payload,), scrapes = self.file_torrent(self.bridge, torrent, info_hash)
        self.assertEqual(state["state"], "stoppedUP")
        self.assertEqual(self.trackers(payload["magnet"]), [ORIGINAL_TRACKER])
        self.assertEqual(scrapes, [])

    def test_configured_extras_are_limited_to_explicitly_public_torrents(self):
        with patch.dict(
            os.environ, {"BRIDGE_PUBLIC_TRACKERS": "\n".join(EXTRA_TRACKERS)}
        ):
            bridge = self.load_bridge()
        self.assertEqual(tuple(bridge.PUBLIC_TRACKERS), EXTRA_TRACKERS)

        for private_entry in (b"", b"7:privatei1e"):
            with self.subTest(private_entry=private_entry):
                torrent, info_hash = synthetic_torrent(private_entry)
                state, (payload,), scrapes = self.file_torrent(
                    bridge, torrent, info_hash, seeders=0
                )
                self.assertEqual(state["state"], "stoppedUP")
                self.assertEqual(payload["metadata_wait"], bridge.METADATA_WAIT)
                self.assertEqual(self.trackers(payload["magnet"]), [ORIGINAL_TRACKER])
                self.assertEqual(scrapes, [])

        info_hash = "ab" * 20
        for trackers in ([], [ORIGINAL_TRACKER]):
            with self.subTest(magnet_trackers=trackers):
                magnet = bridge.own_trackers_magnet(info_hash, trackers, "Example")
                state, (payload,), scrapes = self.file_torrent(
                    bridge, None, info_hash, magnet=magnet, seeders=0
                )
                self.assertEqual(state["state"], "stoppedUP")
                self.assertEqual(payload["metadata_wait"], bridge.METADATA_WAIT)
                self.assertEqual(payload["magnet"], magnet)
                self.assertEqual(scrapes, [])

        torrent, info_hash = synthetic_torrent(b"7:privatei0e")
        state, (payload,), scrapes = self.file_torrent(
            bridge, torrent, info_hash, seeders=7
        )
        self.assertEqual(state["state"], "stoppedUP")
        self.assertEqual(payload["metadata_wait"], bridge.PUBLIC_METADATA_WAIT)
        self.assertEqual(
            self.trackers(payload["magnet"]), [ORIGINAL_TRACKER, *EXTRA_TRACKERS]
        )
        self.assertEqual(
            [call.args for call in scrapes],
            [(tracker, info_hash) for tracker in EXTRA_TRACKERS],
        )

        state, payloads, _ = self.file_torrent(bridge, torrent, info_hash, seeders=2)
        self.assertEqual(state["state"], "error")
        self.assertIn("only 2 seeders", state["message"])
        self.assertEqual(payloads, [])

    def test_malformed_private_flags_cannot_trigger_public_tracker_use(self):
        with patch.dict(os.environ, {"BRIDGE_PUBLIC_TRACKERS": EXTRA_TRACKERS[0]}):
            bridge = self.load_bridge()
        for flag in (
            b"7:privatei00e",
            b"7:privatei-0e",
            b"7:privatei2e",
            b"7:private1:0",
            b"7:privatei1e7:privatei0e",
            b"7:privatei0e7:privatei1e",
        ):
            with self.subTest(flag=flag):
                torrent, info_hash = synthetic_torrent(flag)
                state, payloads, scrapes = self.file_torrent(bridge, torrent, info_hash)
                self.assertEqual(state["state"], "error")
                self.assertEqual(payloads, [])
                self.assertEqual(scrapes, [])

    def test_cloud_import_links_streamed_files_and_defers_everything_else(self):
        scriptfile = BRIDGE_DIR / "cloud-import"
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            src = tmp / "dl" / "Film.mkv"
            src.parent.mkdir()
            src.symlink_to("/cloud/virtual/movies/Film_2020_abcd1234.mkv")

            def run(source, dest, mode):
                return subprocess.run(
                    ["sh", str(scriptfile), str(source), str(dest)],
                    env={"PATH": os.defpath, "Radarr_TransferMode": mode},
                    capture_output=True,
                    text=True,
                    check=True,
                ).stdout.strip()

            # HardLink import of a streamed file: a symlink in the library, source kept.
            dest = tmp / "lib" / "Film (2020)" / "Film (2020) Bluray-1080p.mkv"
            self.assertEqual(run(src, dest, "HardLink"), "[MoveStatus] MoveComplete")
            self.assertEqual(os.readlink(dest), os.readlink(src))
            self.assertTrue(src.is_symlink())
            # A rename moves the link itself.
            renamed = dest.with_name("Film (2020) Remux-1080p.mkv")
            self.assertEqual(run(dest, renamed, "Move"), "[MoveStatus] MoveComplete")
            self.assertFalse(dest.is_symlink())
            self.assertTrue(renamed.is_symlink())
            # A link that only looks like Flodni's is not followed.
            for i, sneaky in enumerate(
                (
                    "/cloud/virtual/../../synthetic-outside/file.mkv",
                    "/cloud/state/x.mkv",
                )
            ):
                fake = tmp / "dl" / f"Sneaky{i}.mkv"
                fake.symlink_to(sneaky)
                self.assertEqual(
                    run(fake, tmp / "lib" / fake.name, "HardLink"),
                    "[MoveStatus] DeferMove",
                )
            # A downloaded file, or a link elsewhere: Radarr does its own transfer.
            real = tmp / "dl" / "Other.mkv"
            real.write_bytes(b"x")
            other = tmp / "dl" / "Elsewhere.mkv"
            other.symlink_to(real)
            for source in (real, other):
                target = tmp / "lib" / source.name
                self.assertEqual(
                    run(source, target, "HardLink"), "[MoveStatus] DeferMove"
                )
                self.assertFalse(target.exists())
            self.assertEqual(
                subprocess.run(
                    ["sh", str(scriptfile)], capture_output=True, text=True, check=True
                ).stdout.strip(),
                "[MoveStatus] DeferMove",
            )

    def test_cloud_bridge_never_revives_a_deleted_torrent(self):
        bridge = self.bridge
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "torrents.json"
            # A malformed orphan from the old race now blocks startup.
            # Exercise deletion against a valid interrupted grab.
            first = "a" * 40
            row = bridge.Store.new_job(first, "Synthetic", "sonarr-cloud")
            path.write_text(json.dumps({first: row}))
            store = bridge.Store(path)
            self.assertEqual([t["hash"] for t in store.all()], [first])
            store.remove(first)
            job = self.pending_job(store, "cc", "Synthetic", "radarr-cloud")
            # Sonarr deleted the grab; the filing thread then times out.
            store.remove("cc")
            store.fail(job, "no metadata after 300s")
            self.assertEqual(store.all(), [])
            job = self.pending_job(store, "cc", "Synthetic", "radarr-cloud")
            store.fail(job, "x")
            self.assertEqual(store.get("cc")["state"], "error")
            self.assertEqual(
                json.loads(path.read_text())["cc"]["category"], "radarr-cloud"
            )

    def test_cloud_bridge_files_a_grab_and_answers_like_qbittorrent(self):
        bridge = self.bridge
        torrent = (
            b"d8:announce35:https://tracker.example.invalid/ann4:infod6:lengthi10e4:name"
            b"9:Film.20207:privatei1eee"
        )
        info_hash, name, trackers = bridge.torrent_identity(torrent)
        self.assertEqual(
            (name, trackers), ("Film.2020", ["https://tracker.example.invalid/ann"])
        )
        b32 = base64.b32encode(bytes.fromhex(info_hash)).decode()
        self.assertEqual(
            bridge.magnet_identity(f"magnet:?xt=urn:btih:{b32}&dn=x")[0], info_hash
        )
        magnet = bridge.own_trackers_magnet(info_hash, trackers, name)
        self.assertTrue(magnet.startswith(f"magnet:?xt=urn:btih:{info_hash}&"))

        boundary = "XYZ"
        body = (
            (
                f'--{boundary}\r\nContent-Disposition: form-data; name="category"\r\n\r\nradarr-cloud\r\n'
                f'--{boundary}\r\nContent-Disposition: form-data; name="torrents"; filename="a.torrent"\r\n'
                "Content-Type: application/x-bittorrent\r\n\r\n"
            ).encode()
            + torrent
            + f"\r\n--{boundary}--\r\n".encode()
        )
        fields, files = bridge.parse_form(
            f"multipart/form-data; boundary={boundary}", body
        )
        self.assertEqual(fields, {"category": "radarr-cloud"})
        self.assertEqual(files, [("torrents", torrent)])

        calls = []

        def fake_request(url, data=None, headers=None, timeout=60, method=None):
            calls.append((url, data))
            if url.endswith("/api/library/add"):
                return {
                    "files": [
                        {"fuse_path": "movies/Film_2020_1080p_abcd1234.mkv", "size": 10}
                    ]
                }
            raise AssertionError(url)

        def fake_app_get(app, path):
            if path.startswith("/history?"):
                return {"records": [{"movieId": 7}]}
            if path == "/movie/7":
                return {"title": "Film", "year": 2020, "imdbId": "tt0000000"}
            raise AssertionError(path)

        with (
            tempfile.TemporaryDirectory() as tmp,
            patch.object(bridge, "request", fake_request),
            patch.object(bridge, "app_get", fake_app_get),
            patch.object(bridge, "LINK_ROOT", Path(tmp) / "links"),
        ):
            bridge.LINK_ROOT.mkdir()
            bridge.Bridge.store = bridge.Store(Path(tmp) / "torrents.json")
            bridge.Bridge.password = "pw"
            server = ThreadingHTTPServer(("127.0.0.1", 0), bridge.Bridge)
            threading.Thread(target=server.serve_forever, daemon=True).start()
            base = f"http://127.0.0.1:{server.server_address[1]}/api/v2"
            try:

                def call(path, data=None, cookie=None, ctype=None):
                    req = urllib.request.Request(base + path, data=data)
                    if cookie:
                        req.add_header("Cookie", cookie)
                    if ctype:
                        req.add_header("Content-Type", ctype)
                    with urllib.request.urlopen(req, timeout=10) as r:
                        return r.read(), r.headers

                with self.assertRaises(urllib.error.HTTPError) as caught:
                    call("/torrents/info")
                caught.exception.close()
                bad, _ = call(
                    "/auth/login",
                    b"username=a&password=no",
                    ctype="application/x-www-form-urlencoded",
                )
                self.assertEqual(bad, b"Fails.")
                ok, headers = call(
                    "/auth/login",
                    b"username=a&password=pw",
                    ctype="application/x-www-form-urlencoded",
                )
                self.assertEqual(ok, b"Ok.")
                cookie = headers["Set-Cookie"].split(";")[0]
                self.assertTrue(
                    json.loads(call("/app/preferences", cookie=cookie)[0])[
                        "max_ratio_enabled"
                    ]
                )
                # A URL other than a magnet is refused: the bridge fetches nothing.
                refused, _ = call(
                    "/torrents/add",
                    b"category=radarr-cloud&urls=https%3A%2F%2Ftorrent.example.invalid%2Fa.torrent",
                    cookie,
                    "application/x-www-form-urlencoded",
                )
                self.assertEqual(refused, b"Fails.")
                added, _ = call(
                    "/torrents/add",
                    body,
                    cookie,
                    f"multipart/form-data; boundary={boundary}",
                )
                self.assertEqual(added, b"Ok.")
                deadline = time.monotonic() + 10
                while True:
                    info = json.loads(
                        call("/torrents/info?category=radarr-cloud", cookie=cookie)[0]
                    )
                    if (
                        info
                        and info[0]["state"] != "metaDL"
                        or time.monotonic() > deadline
                    ):
                        break
                    time.sleep(0.05)
                self.assertEqual(info[0]["state"], "stoppedUP", info)
                self.assertEqual(info[0]["progress"], 1)
                content = Path(info[0]["content_path"])
                self.assertNotEqual(str(content), info[0]["save_path"])
                link = content / "Film_2020_1080p_abcd1234.mkv"
                self.assertEqual(
                    os.readlink(link),
                    "/cloud/virtual/movies/Film_2020_1080p_abcd1234.mkv",
                )
                payload = calls[-1][1]
                self.assertEqual(
                    (payload["title"], payload["year"], payload["imdb"]),
                    ("Film", 2020, "tt0000000"),
                )
                # The magnet names the torrent's own tracker and nothing else.
                self.assertEqual(
                    urllib.parse.parse_qs(payload["magnet"].split("?", 1)[1])["tr"],
                    ["https://tracker.example.invalid/ann"],
                )
                for unsafe in (
                    "../../synthetic-outside/file.mkv",
                    "/synthetic-outside/file.mkv",
                ):
                    with self.assertRaises(ValueError):
                        bridge.link_targets([unsafe])
                files = json.loads(
                    call(f"/torrents/files?hash={info_hash.upper()}", cookie=cookie)[0]
                )
                self.assertEqual(files[0]["name"], link.name)
                call(
                    "/torrents/delete",
                    f"hashes={info_hash}&deleteFiles=true".encode(),
                    cookie,
                    "application/x-www-form-urlencoded",
                )
                self.assertFalse(link.is_symlink())
                self.assertEqual(
                    json.loads(call("/torrents/info", cookie=cookie)[0]), []
                )
            finally:
                server.shutdown()
                server.server_close()
