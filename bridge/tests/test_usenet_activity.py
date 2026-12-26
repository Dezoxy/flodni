"""Process-only Bridge pressure and error counts, using synthetic jobs."""

import errno
import io
import json
import threading
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest


class UsenetActivityChecks(LocalBridgeTest):
    category = "sonarr-usenet"

    def setUp(self):
        super().setUp()
        b = self.bridge
        (b.LINK_ROOT / self.category).mkdir(parents=True)
        self.news = b.Usenet("synthetic")
        self.server = SimpleNamespace(
            usenet=self.news, store=None, credentials=(), bridge_version="test"
        )
        self.answer = {
            "id": "f" * 64,
            "files": [{"path": "usenet/" + "f" * 64 + "/input.mkv", "size": 1}],
        }

    def snapshot(self):
        return self.bridge.dashboard_snapshot(self.server, None)["usenet_activity"]

    def enqueue(self, payload):
        with patch.object(threading, "Thread") as thread:
            uid = self.news.add(self.category, "Synthetic.nzb", payload)
        if not thread.called:
            return uid, None
        call = thread.call_args.kwargs
        return uid, lambda: call["target"](*call["args"])

    def test_only_status_matched_single_headers_and_no_private_text(self):
        class Core(BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                self.send_response(self.code)
                for name, value in self.fields:
                    self.send_header("X-Flodni-NZB-" + name, value)
                self.end_headers()
                self.wfile.write(b"private-synthetic-response")

            def log_message(self, *_):
                pass

        b = self.bridge
        b.FLODNI_URL = self.serve(Core)
        timeout = ("Failure", "provider_timeout")
        other = ("Failure", "provider_other")
        missing = ("Reason", "article_missing")
        for i, (code, fields, cause) in enumerate(
            (
                (400, [missing], "admission_rejected"),
                (413, [timeout], "admission_rejected"),
                (422, [], "admission_rejected"),
                (422, [missing], "article_missing"),
                (422, [missing, missing], "admission_rejected"),
                (429, [timeout], "core_busy"),
                (409, [other], "core_storage"),
                (507, [], "core_storage"),
                (502, [timeout], "provider_timeout"),
                (504, [other], "provider_other"),
                (502, [other], "provider_other"),
                (504, [timeout], "provider_timeout"),
                (502, [timeout, timeout], "core_failure"),
                (504, [other, timeout], "core_timeout"),
                (502, [("Failure", "provider_other,provider_timeout")], "core_failure"),
                (502, [("Failure", "private-synthetic-header")], "core_failure"),
                (504, [("Failure", "PROVIDER_TIMEOUT")], "core_timeout"),
                (502, [missing], "core_failure"),
                (504, [], "core_timeout"),
                (503, [timeout], "core_failure"),
                (201, [timeout], "core_malformed"),
            )
        ):
            with self.subTest(code=code, fields=fields):
                Core.code, Core.fields = code, fields
                before = self.snapshot()
                uid, run = self.enqueue(f"private-synthetic-nzb-{i}".encode())
                run()
                state = "Failed" if code in (400, 413, 422) else "Paused"
                self.assertEqual(self.news.jobs[uid]["status"], state)
                after = self.snapshot()
                self.assertEqual(after[cause], before[cause] + 1)
                self.assertEqual(after["probe_count"], i + 1)
                self.assertEqual(after["wait_count"], i + 1)
                self.assertEqual(after["refusals"], 0)
                self.assertEqual(after["slots_active"], 0)
        for value in (
            b.log.mock_calls,
            self.snapshot(),
            self.news.path.read_text(),
            self.news.poll("history", {}),
        ):
            self.assertNotIn("private-synthetic", str(value))
        self.assertNotIn("probe_count", self.news.path.read_text())

    def test_created_reply_is_complete_bounded_and_unambiguous(self):
        class Core(BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                self.send_response(201)
                for key, value in self.fields:
                    self.send_header(key, value)
                self.end_headers()
                self.wfile.write(self.payload)

            def log_message(self, *_):
                pass

        b = self.bridge
        b.FLODNI_URL = self.serve(Core)
        raw = json.dumps(self.answer).encode()
        limit = 128 * 1024
        boundary = raw.ljust(limit)
        length = ("Content-Length", str(len(raw)))
        chunked = ("Transfer-Encoding", "chunked")
        chunk = f"{len(raw):x}\r\n".encode() + raw + b"\r\n"
        for i, (case, headers, body, valid) in enumerate(
            (
                ("legacy", [], raw, True),
                ("declared", [length], raw, True),
                ("chunked", [chunked], chunk + b"0\r\n\r\n", True),
                ("boundary", [("Content-Length", str(limit))], boundary, True),
                ("extra byte", [], boundary + b"x", False),
                ("oversize", [("Content-Length", str(limit + 1))], raw, False),
                ("truncated", [("Content-Length", str(len(raw) + 1))], raw, False),
                ("bad length", [("Content-Length", "-1")], raw, False),
                ("duplicate length", [length, length], raw, False),
                ("conflicting framing", [length, chunked], chunk + b"0\r\n\r\n", False),
                ("missing chunk", [chunked], chunk, False),
                ("duplicate coding", [chunked, chunked], chunk + b"0\r\n\r\n", False),
                ("unknown coding", [("Transfer-Encoding", "custom")], raw, False),
                ("id", [], b'{"id":"private-synthetic",' + raw[1:], False),
                ("nested", [], raw.replace(b'"size":', b'"size":-1,"size":'), False),
                ("encoding", [], raw.decode().encode("utf-16"), False),
                ("invalid utf8", [], b'{"x":"\xff",' + raw[1:], False),
                ("constant", [], b'{"x":NaN,' + raw[1:], False),
                ("infinity", [], b'{"x":1e9999,' + raw[1:], False),
            )
        ):
            with self.subTest(case=case):
                Core.fields, Core.payload = headers, body
                before = self.snapshot()
                uid, run = self.enqueue(f"created-{i}".encode())
                run()
                job = self.news.jobs[uid]
                self.assertEqual(job["status"], "Completed" if valid else "Paused")
                self.assertEqual(b.job_folder(job).exists(), valid)
                after = self.snapshot()
                self.assertEqual(
                    after["core_malformed"], before["core_malformed"] + int(not valid)
                )
                self.assertEqual(after["transport_failure"], 0)
                self.assertEqual(after["slots_active"], 0)
        for value in (
            b.log.mock_calls,
            self.snapshot(),
            self.news.path.read_text(),
            self.news.poll("history", {}),
        ):
            self.assertNotIn("private-synthetic", str(value))

    def test_queue_slots_wait_removed_in_flight_and_saturation(self):
        b = self.bridge
        with patch.object(b.time, "monotonic_ns", return_value=1_000_000):
            uid, first = self.enqueue(b"first")
            other, second = self.enqueue(b"second")
        self.assertEqual(self.enqueue(b"second"), (other, None))
        self.assertEqual(self.enqueue(b"third"), (None, None))
        self.news.remove({"value": other})
        self.assertEqual(self.snapshot()["slots_active"], 2)
        second()
        self.assertEqual(self.snapshot()["probe_count"], 0)
        self.assertEqual(self.snapshot()["wait_count"], 0)
        self.assertEqual(self.snapshot()["slots_active"], 1)

        def probe(_):
            self.news.remove({"value": uid})
            self.assertEqual(self.snapshot()["slots_active"], 1)
            return self.answer

        with (
            patch.object(b.time, "monotonic_ns", side_effect=[11_000_000, 41_000_000]),
            patch.object(b, "submit_nzb", side_effect=probe),
        ):
            first()
        got = self.snapshot()
        for key, value in {
            "slots_active": 0,
            "slots_peak": 2,
            "slots_limit": 2,
            "slots_busy": 1,
            "refusals": 1,
            "wait_count": 1,
            "wait_ms": 10,
            "probe_count": 1,
            "probe_ms": 30,
            "retries": 0,
        }.items():
            self.assertEqual(got[key], value, key)
        self.assertEqual(self.news.jobs, {})

    def test_retries_require_prior_saved_failure_and_new_job(self):
        b = self.bridge
        uid, run = self.enqueue(b"repeat")
        with patch.object(b, "submit_nzb", side_effect=b.UnsupportedNZB("fixture")):
            run()
        other, run = self.enqueue(b"repeat")
        self.assertNotEqual(other, uid)
        self.assertEqual(self.snapshot()["retries"], 1)
        with patch.object(b, "submit_nzb", side_effect=TimeoutError("private")):
            run()
        self.assertEqual(self.enqueue(b"repeat"), (other, None))
        self.assertEqual(self.snapshot()["transport_failure"], 1)
        self.assertEqual(self.snapshot()["retries"], 1)
        self.server.usenet = b.Usenet("synthetic")
        self.assertFalse(
            any(v for k, v in self.snapshot().items() if k != "slots_limit")
        )

    def test_refusals_do_not_include_polls_or_unauthenticated_uploads(self):
        b = self.bridge
        handler = SimpleNamespace(
            usenet=self.news,
            reply=lambda _, status=200: status,
            headers={"Content-Length": "1"},
            connection=SimpleNamespace(settimeout=lambda _: None),
            rfile=io.BytesIO(b""),
        )
        fields = {"mode": "addfile", "cat": self.category, "apikey": self.news.key}
        with patch.object(b, "usenet_ready", return_value=False):
            self.assertEqual(
                b.Bridge.sab(handler, "POST", fields | {"apikey": "wrong"}), 403
            )
            self.assertEqual(
                b.Bridge.sab(handler, "GET", fields | {"mode": "version"}), 503
            )
            self.assertEqual(b.Bridge.sab(handler, "POST", fields), 503)
        with patch.object(b, "usenet_ready", return_value=True):
            with self.news.uploads, self.news.uploads:
                self.assertEqual(b.Bridge.sab(handler, "POST", fields), 503)
            self.assertEqual(b.Bridge.sab(handler, "POST", fields), 400)
            handler.headers["Content-Length"] = "bad"
            self.assertEqual(b.Bridge.sab(handler, "POST", fields), 400)
            handler.headers["Content-Length"] = str(2 * b.NZB_LIMIT)
            self.assertEqual(b.Bridge.sab(handler, "POST", fields), 413)
        got = self.snapshot()
        self.assertEqual(
            (
                got["refusals"],
                got["upload_busy"],
                got["admission_unavailable"],
                got["invalid_upload"],
            ),
            (5, 1, 1, 3),
        )

    def test_count_upload_read_failure_but_never_refuse_twice_on_reply_failure(self):
        def disconnected(*_):
            raise BrokenPipeError

        b = self.bridge
        handler = SimpleNamespace(
            usenet=self.news,
            reply=disconnected,
            headers={"Content-Length": "0"},
            connection=SimpleNamespace(settimeout=lambda _: None),
            rfile=SimpleNamespace(read=disconnected),
        )
        fields = {"mode": "addfile", "cat": self.category, "apikey": self.news.key}
        with patch.object(b, "usenet_ready", return_value=True):
            for length in ("0", "1"):
                handler.headers["Content-Length"] = length
                with self.assertRaises(BrokenPipeError):
                    b.Bridge.sab(handler, "POST", fields)
        self.assertEqual(self.snapshot()["refusals"], 2)
        self.assertEqual(self.snapshot()["invalid_upload"], 1)
        self.assertEqual(self.snapshot()["transport_failure"], 1)
        self.assertTrue(self.news.uploads.acquire(blocking=False))
        self.assertTrue(self.news.uploads.acquire(blocking=False))
        self.news.uploads.release()
        self.news.uploads.release()

    def test_expired_clock_samples_cannot_make_totals_negative(self):
        b = self.bridge
        with (
            patch.object(b.time, "monotonic_ns", side_effect=[10, 9, 8]),
            patch.object(b, "submit_nzb", return_value=self.answer),
        ):
            _, run = self.enqueue(b"timing")
            run()
        got = self.snapshot()
        self.assertEqual((got["wait_ms"], got["probe_ms"]), (0, 0))
        self.assertEqual((got["wait_count"], got["probe_count"]), (1, 1))

    def test_local_failures_preserve_policy_and_release_slots(self):
        b = self.bridge
        with (
            patch.object(threading.Thread, "start", side_effect=RuntimeError),
            self.assertRaises(RuntimeError),
        ):
            self.news.add(self.category, "test.nzb", b"1")
        with (
            patch.object(
                b, "save_journal", side_effect=OSError(errno.ENOSPC, "private")
            ),
            self.assertRaises(OSError),
        ):
            self.enqueue(b"2")
        self.assertFalse(self.news.jobs)
        for code in (errno.EDQUOT, errno.EACCES):
            uid, run = self.enqueue(str(code).encode())
            with (
                patch.object(b, "submit_nzb", return_value=self.answer),
                patch.object(
                    b,
                    "job_links",
                    side_effect=[OSError(code, "private"), FileNotFoundError()],
                ),
            ):
                run()
            self.assertEqual(self.news.jobs[uid]["status"], "Paused")
        uid, run = self.enqueue(b"malformed")
        with (
            patch.object(b, "submit_nzb", return_value={"id": "bad"}),
            patch.object(
                b, "save_journal", side_effect=OSError(errno.EACCES, "private")
            ),
        ):
            run()
        self.assertIn(uid, self.news.outcomes.pending)
        got = self.snapshot()
        for key, value in {
            "refusals": 2,
            "worker_failure": 1,
            "staging_failure": 2,
            "bridge_storage": 2,
            "journal_failure": 2,
            "core_malformed": 1,
            "slots_active": 0,
            "probe_count": 3,
        }.items():
            self.assertEqual(got[key], value, key)

    def test_counts_are_atomic_safe_and_never_serialize_while_locked(self):
        activity = self.news.activity
        with ThreadPoolExecutor(max_workers=8) as pool:
            list(pool.map(lambda _: activity.record(core_failure=1), range(500)))
        self.assertEqual(self.snapshot()["core_failure"], 500)
        activity.record(core_failure=2**53)
        self.assertEqual(self.snapshot()["core_failure"], 2**53 - 1)
        self.assertTrue(
            all(type(v) is int and 0 <= v < 2**53 for v in self.snapshot().values())
        )
        with activity.lock:
            self.assertNotIn(
                "usenet_activity", self.bridge.dashboard_snapshot(self.server, None)
            )
