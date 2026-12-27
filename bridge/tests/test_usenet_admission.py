"""Bounded Bridge admission evidence and a replay with gated synthetic probes."""

import errno
import fcntl
import json
import os
import select
import signal
import stat
import subprocess
import sys
import threading
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from datetime import date, timedelta
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import BRIDGE_DIR, LocalBridgeTest


class AdmissionChecks(LocalBridgeTest):
    category = "sonarr-usenet"

    def setUp(self):
        super().setUp()
        b = self.bridge
        (b.LINK_ROOT / self.category).mkdir(parents=True)
        self.directory = os.open(self.root, os.O_DIRECTORY)
        self.addCleanup(os.close, self.directory)
        self.today = date(2027, 1, 1)
        self.enterContext(patch.object(b, "stats_day", side_effect=lambda: self.today))
        self.path = self.root / "admission.json"
        self.restart()

    def restart(self):
        self.news = self.bridge.Usenet("synthetic", self.directory)
        self.activity = self.news.activity
        self.server = SimpleNamespace(
            usenet=self.news, store=None, credentials=(), bridge_version="test"
        )

    def snapshot(self):
        return self.bridge.dashboard_snapshot(self.server, None)["usenet_admission"]

    def add(self, data):
        return self.news.add(self.category, "Private.nzb", data)

    def test_controlled_burst(self):
        self.assertEqual(self.bridge.USENET_JOB_LIMIT, 2)
        self.replay(2)

    def test_controlled_burst_with_two_extra_waiters(self):
        # Test-only backlog. Keep the same single probe and upload limits.
        with patch.object(self.bridge, "USENET_JOB_LIMIT", 4):
            self.restart()
            self.replay(4)

    def replay(self, limit):
        extra = limit - 2
        # Use actual serial workers and a virtual clock. Advance time only at
        # the gates, so host load cannot change the measured milliseconds.
        b = self.bridge
        b.Bridge.counts = b.DailyCounts(self.directory)
        entered, release = threading.Event(), threading.Event()
        calls, workers = [], []
        now = 0

        def probe(data):
            nonlocal now
            calls.append(data)
            if len(calls) == 1:
                now += 7
                raise b.UnsupportedNZB("Private")
            if len(calls) == 2:
                entered.set()
                if not release.wait(5):
                    raise TimeoutError
            else:
                now += 13
            key = "f" * 64
            return {
                "id": key,
                "files": [{"path": f"usenet/{key}/video.mkv", "size": 1}],
            }

        start = threading.Thread.start

        def launch(worker):
            workers.append(worker)
            start(worker)

        def drain():
            for worker in workers:
                worker.join(5)
                self.assertFalse(worker.is_alive())
            self.assertEqual(self.news.poll("queue", {})["queue"]["slots"], [])
            self.assertEqual(self.activity.snapshot()["slots_active"], 0)

        with (
            patch.object(b, "submit_nzb", side_effect=probe),
            patch.object(b, "time", wraps=time) as clock,
            patch.object(threading, "Timer"),  # Existing daily poll flush.
            patch.object(threading.Thread, "start", launch),
        ):
            clock.monotonic_ns.side_effect = lambda: now * 1_000_000
            failed = self.add(b"retry")
            drain()
            self.assertEqual(self.news.jobs[failed]["status"], "Failed")
            first = self.add(b"first")
            try:
                self.assertTrue(entered.wait(5))
                self.assertIsNotNone(self.add(b"second"))
                self.assertEqual(self.add(b"first"), first)
                for i in range(20):
                    self.assertEqual(
                        self.add(f"private-{i}".encode()) is not None, i < extra
                    )
                self.assertIsNone(self.add(b"retry"))
                handler = SimpleNamespace(
                    usenet=self.news,
                    reply=lambda _, status: status,
                    headers={"Content-Length": "1"},
                )
                fields = {
                    "mode": "addfile",
                    "cat": self.category,
                    "apikey": self.news.key,
                }
                with (
                    patch.object(b, "usenet_ready", return_value=True),
                    self.news.uploads,
                    self.news.uploads,
                ):
                    self.assertEqual(b.Bridge.sab(handler, "POST", fields), 503)
                self.assertEqual(calls, [b"retry", b"first"])
                self.assertEqual(self.activity.snapshot()["slots_active"], limit)
                self.assertEqual(
                    len(self.news.poll("queue", {})["queue"]["slots"]), limit
                )
                now += 40
            finally:
                release.set()
            drain()
            burst_ms = now - 7
            self.assertEqual(burst_ms, 40 + (limit - 1) * 13)
            self.assertNotEqual(self.add(b"retry"), failed)
            drain()
        self.assertCountEqual(
            calls,
            [b"retry", b"first", b"second", b"retry"]
            + [f"private-{i}".encode() for i in range(extra)],
        )
        self.assertEqual(self.activity.snapshot()["slots_peak"], limit)
        self.assertEqual(
            sum(j["status"] == "Completed" for j in self.news.jobs.values()), 3 + extra
        )
        report = self.snapshot()
        expected = {
            "new_jobs": 3 + extra,
            "retries": 1,
            "deduplicated_posts": 1,
            "admission_rejected": 1,
            "slots_busy": 21 - extra,
            "refused_retries": 1,
            "upload_busy": 1,
            "refusals": 22 - extra,
        }
        self.assertEqual({k: n for k, n in report["counts"].items() if n}, expected)
        self.assertEqual(report["samples"], 4 + extra)
        for p in (95, 99):
            self.assertEqual(report[f"wait_p{p}_ms"], 40 + 13 * extra)
            self.assertEqual(report[f"probe_p{p}_ms"], 40)
        self.assertFalse(self.path.exists())
        self.activity.flush()
        self.assertEqual(stat.S_IMODE(self.path.stat().st_mode), 0o600)
        self.assertEqual(
            json.loads(self.path.read_bytes()),
            {"version": 1, "days": {"2027-01-01": expected}},
        )
        stats = (self.root / "stats.json").read_bytes()
        self.restart()
        self.assertEqual(self.snapshot()["counts"], report["counts"])
        self.assertEqual(self.snapshot()["samples"], 0)
        self.assertEqual(self.activity.snapshot()["probe_count"], 0)
        self.assertEqual((self.root / "stats.json").read_bytes(), stats)
        if __name__ == "__main__":
            print(
                json.dumps(
                    report
                    | {
                        "job_limit": limit,
                        "max_job_payload_bytes": b.NZB_LIMIT * limit,
                        "simulated_burst_drain_ms": burst_ms,
                        "slots_after": 0,
                    },
                    sort_keys=True,
                )
            )

    def test_window_expires_old_pairs_and_keeps_real_zero(self):
        keys = ("wait_p95_ms", "wait_p99_ms", "probe_p95_ms", "probe_p99_ms")
        report = self.snapshot()
        self.assertEqual((report["today"], report["days"]), ("2027-01-01", 30))
        self.assertEqual((report["window"], report["samples"]), (256, 0))
        self.assertEqual([report[k] for k in keys], [None] * 4)
        self.activity.record(wait_ms=0, probe_ms=0, wait_count=1, probe_count=1)
        self.assertEqual([self.snapshot()[k] for k in keys], [0] * 4)
        for i in [999] * 20 + list(range(1, 257)):
            self.activity.record(wait_count=1, probe_count=1, wait_ms=i, probe_ms=i * 2)
        report = self.snapshot()
        self.assertEqual(report["samples"], 256)
        self.assertEqual([report[k] for k in keys], [244, 254, 488, 508])
        with self.activity.lock:
            snapshot = self.bridge.dashboard_snapshot(self.server, None)
        self.assertNotIn("usenet_admission", snapshot)
        self.assertNotIn("usenet_activity", snapshot)

    def test_retention_and_overflow_across_restart(self):
        maximum = (1 << 53) - 1
        self.activity.record(core_failure=maximum + 1, journal_failure=2)
        self.activity.flush()
        self.today += timedelta(days=29)
        self.restart()
        self.activity.record(core_failure=2)
        self.assertEqual(self.snapshot()["counts"]["core_failure"], maximum)
        self.assertEqual(self.snapshot()["counts"]["journal_failure"], 2)
        self.activity.flush()
        self.today += timedelta(days=1)
        self.assertEqual(self.snapshot()["counts"]["core_failure"], 2)
        self.restart()
        self.activity.flush()
        self.assertEqual(
            json.loads(self.path.read_bytes())["days"],
            {"2027-01-30": {"core_failure": 2}},
        )

    def test_invalid_snapshots_stay_private_and_untouched(self):
        valid = b'{"version":1,"days":{"2027-01-01":{"core_busy":1}}}'
        for raw in (
            valid[:-1],
            valid.replace(b'"version":1', b'"version":true'),
            valid.replace(b'"core_busy"', b'"private"'),
            valid.replace(b'"core_busy"', b'"upload_busy"'),
            valid.replace(b'"core_busy"', b'"bridge_storage"'),
            valid.replace(b'"core_busy"', b'"refused_retries"'),
            valid.replace(b'"core_busy":1', b'"core_busy":2,"core_busy":1'),
            valid.replace(b"2027-01-01", b"2027-01-02"),
            valid.replace(b"2027-01-01", b"20270101"),
            valid.ljust(256 * 1024 + 1),
            *[
                valid.replace(b'busy":1', b'busy":' + n)
                for n in (b"0", b"-1", b"true", b"9007199254740992", b"null")
            ],
        ):
            with self.subTest(raw=raw[:64]):
                self.path.write_bytes(raw)
                self.restart()
                self.activity.record(core_busy=1)
                self.activity.flush()
                self.assertEqual(self.snapshot()["status"], "degraded")
                self.assertEqual(self.snapshot()["counts"], {})
                self.assertEqual(self.activity.snapshot()["core_busy"], 1)
                self.assertEqual(self.path.read_bytes(), raw)
        self.assertNotIn("private", str(self.bridge.log.mock_calls))

    def test_links_and_replaced_file_are_never_written(self):
        target = self.root / "other"
        target.write_text('{"version":1,"days":{}}')
        self.path.symlink_to(target)
        self.restart()
        self.assertEqual(self.snapshot()["status"], "degraded")
        self.path.unlink()
        self.path.hardlink_to(target)
        self.restart()
        self.assertEqual(self.snapshot()["status"], "degraded")
        self.path.unlink()
        self.restart()
        self.activity.record(core_busy=1)
        self.path.write_text("private")
        self.activity.flush()
        self.assertEqual(self.snapshot()["status"], "degraded")
        self.assertEqual(self.path.read_text(), "private")
        self.assertEqual(target.read_text(), '{"version":1,"days":{}}')

    def test_writer_start_failure_degrades_independently_and_closes_fd(self):
        dup = os.dup(self.directory)
        with (
            patch.object(os, "dup", return_value=dup),
            patch.object(threading.Thread, "start", side_effect=OSError("private")),
            self.activity.writer(),
        ):
            self.assertEqual(self.snapshot()["status"], "degraded")
            self.activity.record(core_busy=1)
            self.assertEqual(self.activity.snapshot()["core_busy"], 1)
        with self.assertRaises(OSError):
            os.fstat(dup)

    def test_write_failure_does_not_change_filing_or_latency(self):
        b = self.bridge
        self.activity.record(core_failure=1)
        with patch.object(os, "replace", side_effect=OSError(errno.ENOSPC, "private")):
            self.activity.flush()
        with patch.object(threading.Thread, "start"):
            uid = self.add(b"retry")
        with patch.object(b, "submit_nzb", side_effect=b.UnsupportedNZB("private")):
            self.news.file(uid, b"retry")
        self.assertEqual(self.news.jobs[uid]["status"], "Failed")
        self.assertEqual(self.snapshot()["status"], "degraded")
        self.assertEqual(self.snapshot()["samples"], 1)
        self.assertFalse(self.path.exists())
        self.assertFalse(list(self.root.glob(".stats-*")))
        self.assertNotIn("private", str(b.log.mock_calls))

    def test_flush_does_not_hold_locks_or_lose_concurrent_events(self):
        started, resume = threading.Event(), threading.Event()
        replace = os.replace

        def block(*args, **kwargs):
            started.set()
            self.assertTrue(resume.wait(5))
            replace(*args, **kwargs)

        with (
            ThreadPoolExecutor(max_workers=1) as pool,
            patch.object(os, "replace", side_effect=block),
        ):
            self.activity.record(core_busy=1)
            future = pool.submit(self.activity.flush)
            try:
                self.assertTrue(started.wait(5))
                self.assertFalse(self.activity.lock.locked())
                self.assertFalse(self.news.lock.locked())
                self.activity.record(core_busy=1)
                self.assertEqual(self.snapshot()["counts"]["core_busy"], 2)
            finally:
                resume.set()
            future.result(5)
        self.activity.flush()
        self.restart()
        self.assertEqual(self.snapshot()["counts"]["core_busy"], 2)

    def test_shutdown_and_periodic_flush(self):
        b = self.bridge
        os.environ["FLODNI_USENET_ENABLED"] = "1"
        (self.root / "cloud-bridge-usenet-key").write_text("a" * 32)
        (self.root / "cloud-bridge-password").write_text("synthetic")

        def serve():
            activity = b.Bridge.usenet.activity
            activity.record(core_busy=1)
            deadline = time.monotonic() + 3
            while not self.path.exists() and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(self.path.exists())
            activity.record(provider_timeout=1)

        with (
            patch.object(b, "BridgeServer") as server,
            patch.object(b, "ADMISSION_FLUSH", 0.02),
        ):
            server.return_value.serve_forever.side_effect = serve
            try:
                b.main([])
            finally:
                os.close(b.Bridge.counts.directory)
        self.restart()
        totals = self.snapshot()["counts"]
        self.assertEqual((totals["core_busy"], totals["provider_timeout"]), (1, 1))

    def test_sigterm_flushes_pending_batch_before_exit(self):
        (self.root / "cloud-bridge-usenet-key").write_text("a" * 32)
        (self.root / "cloud-bridge-password").write_text("synthetic")
        # Use the real main loop and writer, isolated from the test runner.
        # Mark the batch dirty only once the loop has begun serving.
        run = """
import signal
import flodni_bridge as bridge

class Loopback(bridge.BridgeServer):
    ready = False

    def __init__(self, address, handler):
        super().__init__(("127.0.0.1", 0), handler)

    def service_actions(self):
        if not self.ready:
            self.ready = True
            bridge.Bridge.usenet.activity.record(core_busy=2)
            print("ready", flush=True)
        super().service_actions()

replace = bridge.replace_stats
def final_write(directory, filename, days, stamp):
    if filename == bridge.ADMISSION_FILE:
        # A second stop during cleanup must not interrupt this write.
        signal.raise_signal(signal.SIGTERM)
    return replace(directory, filename, days, stamp)

signal.signal(signal.SIGTERM, signal.SIG_DFL)
bridge.BridgeServer = Loopback
bridge.stats_day = lambda: bridge.date(2027, 1, 1)
bridge.replace_stats = final_write
bridge.log = lambda message: None
bridge.main([])
assert signal.getsignal(signal.SIGTERM) == signal.SIG_DFL
"""
        with subprocess.Popen(
            [sys.executable, "-B", "-c", run],
            cwd=BRIDGE_DIR,
            env={**os.environ, "FLODNI_USENET_ENABLED": "1"},
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        ) as child:
            try:
                self.assertTrue(select.select([child.stdout], [], [], 5)[0])
                self.assertEqual(child.stdout.readline(), b"ready\n")
                self.assertFalse(self.path.exists())
                child.terminate()
                self.assertEqual(child.wait(timeout=5), 0)
            finally:
                if child.poll() is None:
                    child.kill()
        self.restart()
        self.assertEqual(self.snapshot()["counts"]["core_busy"], 2)

    def test_keyboard_interrupt_preserves_inherited_sigterm_and_flushes(self):
        b = self.bridge
        os.environ["FLODNI_USENET_ENABLED"] = "1"
        (self.root / "cloud-bridge-usenet-key").write_text("a" * 32)
        (self.root / "cloud-bridge-password").write_text("synthetic")

        def serve():
            b.Bridge.usenet.activity.record(provider_timeout=1)
            raise KeyboardInterrupt

        with (
            patch.object(b, "BridgeServer") as server,
            patch.object(signal, "getsignal", return_value=signal.SIG_IGN),
            patch.object(signal, "signal") as install,
        ):
            server.return_value.serve_forever.side_effect = serve
            try:
                with self.assertRaises(KeyboardInterrupt):
                    b.main([])
            finally:
                os.close(b.Bridge.counts.directory)
            install.assert_not_called()
        self.restart()
        self.assertEqual(self.snapshot()["counts"]["provider_timeout"], 1)

    def test_slow_writer_keeps_its_own_locked_descriptor(self):
        b = self.bridge
        duplicate = os.open(self.root, os.O_DIRECTORY)
        fcntl.flock(duplicate, fcntl.LOCK_EX | fcntl.LOCK_NB)
        activity = b.UsenetActivity(duplicate)
        started, resume = threading.Event(), threading.Event()
        worker = []
        replace = os.replace

        def block(*args, **kwargs):
            worker.append(threading.current_thread())
            started.set()
            self.assertTrue(resume.wait(5))
            replace(*args, **kwargs)

        with patch.object(os, "replace", side_effect=block):
            try:
                with activity.writer():
                    activity.record(core_busy=1)
                self.assertTrue(started.is_set())
                os.close(duplicate)
                with self.assertRaises(BlockingIOError):
                    fcntl.flock(self.directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
            finally:
                resume.set()
                worker[0].join(3)
        self.assertFalse(worker[0].is_alive())
        fcntl.flock(self.directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        self.restart()
        self.assertEqual(self.snapshot()["counts"]["core_busy"], 1)


if __name__ == "__main__":
    unittest.main()
