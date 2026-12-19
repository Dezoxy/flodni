"""Private daily Bridge totals. All submissions and polls use synthetic data."""

import contextlib
import io
import json
import os
import stat
import subprocess
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
from datetime import date, timedelta
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest


class BridgeCounts(LocalBridgeTest):
    torrent = "sonarr-cloud"
    sab = "radarr-usenet"

    def setUp(self):
        super().setUp()
        b = self.bridge
        b.STATE_DIR = self.root.resolve()
        self.path = self.root / "stats.json"
        self.fd = os.open(b.STATE_DIR, os.O_DIRECTORY)
        self.addCleanup(os.close, self.fd)
        self.day = date(2026, 12, 31)
        self.enterContext(patch.object(b, "stats_day", side_effect=lambda: self.day))
        self.timer = self.enterContext(patch.object(threading, "Timer"))
        self.restart()

    def restart(self):
        b = self.bridge
        b.Bridge.counts = self.counts = b.DailyCounts(self.fd)
        self.store = b.Store(self.root / "torrents.json")
        self.usenet = b.Usenet("synthetic")
        self.handler = SimpleNamespace(
            store=self.store,
            usenet=self.usenet,
            reply=lambda body, status=200, **kw: (status, body),
        )

    def snapshot(self):
        return json.loads(self.path.read_bytes())["days"]

    def totals(self, category):
        return self.snapshot()[self.day.isoformat()][category]

    def submit(self, *hashes):
        urls = "\n".join(f"magnet:?xt=urn:btih:{h:040x}&dn=Private" for h in hashes)
        return self.bridge.Bridge.add(
            self.handler, {"category": self.torrent, "urls": urls}, []
        )

    def cli(self, exit_code=0):
        out, err = io.StringIO(), io.StringIO()
        with (
            contextlib.redirect_stdout(out),
            contextlib.redirect_stderr(err),
            patch.object(self.bridge, "start_server", side_effect=AssertionError),
            patch.object(self.bridge, "flodni_auth", side_effect=AssertionError),
        ):
            try:
                self.bridge.main(["--stats"])
            except SystemExit as exc:
                self.assertEqual(exc.code, exit_code)
            else:
                self.assertEqual(exit_code, 0)
        self.assertEqual(err.getvalue(), "")
        self.assertNotIn("Private", out.getvalue())
        return json.loads(out.getvalue())

    def test_batch_counts_busy_duplicate_and_oversized_separately(self):
        with patch.object(threading.Thread, "start"):
            self.assertEqual(self.submit(1, 1, 2), (200, "Ok."))
            self.assertEqual(self.submit(2, 1), (200, "Ok."))
            self.assertEqual(self.submit(*range(3, 10)), (503, "busy"))
            self.assertEqual(self.submit(*range(3, 12)), (200, "Fails."))
            self.assertEqual(self.submit(), (200, "Fails."))
        self.assertEqual(
            self.totals(self.torrent),
            {
                "posts": 4,
                "items": 21,
                "jobs": 2,
                "deduplicated_posts": 1,
                "deduplicated_items": 3,
                "saturated": 1,
                "oversized": 1,
            },
        )
        self.assertEqual(stat.S_IMODE(self.path.stat().st_mode), 0o600)
        self.assertNotIn("Private", self.path.read_text())
        self.assertNotIn(f"{1:040x}", self.path.read_text())

    def test_concurrent_posts_and_one_staged_season_pack(self):
        b = self.bridge

        def file(store, job, *_):
            store.complete(
                job,
                [
                    {"fuse_path": "tv/Private/One.mkv"},
                    {"fuse_path": "tv/Private/Two.mkv"},
                ],
            )

        (b.LINK_ROOT / self.torrent).mkdir(parents=True)
        started = []
        start = threading.Thread.start

        def launch(worker):
            if worker.daemon:
                started.append(worker)
            start(worker)

        with (
            patch.object(b, "file_torrent", file),
            patch.object(threading.Thread, "start", launch),
        ):
            with ThreadPoolExecutor(5) as pool:
                results = list(pool.map(self.submit, [1] * 12))
            for worker in started:
                worker.join(5)
                self.assertFalse(worker.is_alive())
        self.assertEqual(results, [(200, "Ok.")] * 12)
        self.assertEqual(
            self.totals(self.torrent),
            {
                "posts": 12,
                "items": 12,
                "deduplicated_items": 11,
                "deduplicated_posts": 11,
                "jobs": 1,
                "staged": 1,
            },
        )

    def test_retry_needs_matching_failed_row_and_durable_claim(self):
        key = f"{1:040x}"
        with patch.object(threading.Thread, "start"):
            self.submit(1)
            self.store.fail(self.store.torrents[key], "Private")
            with (
                patch.object(self.store, "save", side_effect=OSError("Private")),
                self.assertRaises(OSError),
            ):
                self.submit(1)
            self.submit(1)
            self.store.fail(self.store.torrents[key], "Private")
            self.store.remove(key)
            self.submit(1)
        self.assertEqual(
            self.totals(self.torrent),
            {
                "posts": 4,
                "items": 4,
                "jobs": 3,
                "failed": 2,
                "retries": 1,
                "admission_failed": 1,
            },
        )

    def test_sab_outcomes_and_retries(self):
        b = self.bridge
        (b.LINK_ROOT / self.sab).mkdir(parents=True)

        def submit(data):
            with patch.object(threading.Thread, "start"):
                return self.usenet.add(self.sab, "Private.nzb", data)

        first = submit(b"payload")
        self.assertEqual(submit(b"payload"), first)
        other = submit(b"other")
        self.assertIsNone(submit(b"third"))
        with patch.object(b, "submit_nzb", side_effect=b.UnsupportedNZB("Private")):
            self.usenet.file(first, b"payload")
        with patch.object(b, "submit_nzb", side_effect=OSError("Private")):
            self.usenet.file(other, b"other")
        self.assertEqual(submit(b"other"), other)
        retry = submit(b"payload")
        uid = "f" * 64
        result = {
            "id": uid,
            "files": [{"path": f"usenet/{uid}/Private.mkv", "size": 1}],
        }
        with patch.object(b, "submit_nzb", return_value=result):
            self.usenet.file(retry, b"payload")
        self.assertEqual(
            self.totals(self.sab),
            {
                "posts": 6,
                "items": 6,
                "jobs": 3,
                "deduplicated_posts": 2,
                "deduplicated_items": 2,
                "retries": 1,
                "saturated": 1,
                "rejected": 1,
                "held": 1,
                "staged": 1,
            },
        )
        for value in (uid, first, retry, "Private", "payload"):
            self.assertNotIn(value, self.path.read_text())

    def test_restart_counts_interrupted_only_once_and_cli_never_recovers(self):
        with patch.object(threading.Thread, "start"):
            self.submit(1)
            self.usenet.add(self.sab, "Private.nzb", b"data")
        before = {p: p.read_bytes() for p in self.root.glob("*.json")}
        self.assertEqual(
            self.cli(), {"status": "ok", "version": 1, "days": self.snapshot()}
        )
        self.assertEqual(before, {p: p.read_bytes() for p in self.root.glob("*.json")})
        self.restart()
        self.restart()
        for category in (self.torrent, self.sab):
            self.assertEqual(
                self.totals(category),
                {"posts": 1, "items": 1, "jobs": 1, "interrupted": 1},
            )

    def test_delayed_polls_are_batched_and_never_report_import(self):
        self.assertEqual(self.snapshot(), {})
        api = self.bridge.Bridge.api
        for _ in range(10):
            api(self.handler, "torrents/info", {"category": self.torrent}, [])
        self.usenet.poll("history", {"category": self.sab})
        self.usenet.poll("queue", {"category": "Private"})
        api(self.handler, "torrents/files", {"hash": "Private"}, [])
        self.timer.assert_called_once()
        self.assertEqual(self.snapshot(), {})
        self.timer.call_args.args[1]()
        self.assertEqual(
            self.snapshot()[self.day.isoformat()],
            {
                self.torrent: {"info_polls": 10},
                self.sab: {"history_polls": 1},
                "unknown-usenet": {"queue_polls": 1},
                "unknown-cloud": {"files_polls": 1},
            },
        )

    def test_utc_retention_prunes_on_read_write_and_startup(self):
        start = self.day
        for offset in range(31):
            self.day = start + timedelta(days=offset)
            self.counts.record(self.torrent, posts=1)
        days = self.snapshot()
        self.assertEqual(len(days), 30)
        self.assertNotIn(start.isoformat(), days)
        self.day += timedelta(days=1)
        self.assertEqual(len(self.cli()["days"]), 29)
        self.assertEqual(days, self.snapshot())
        self.restart()
        self.assertEqual(len(self.snapshot()), 29)
        self.day += timedelta(days=30)
        self.counts.record(self.torrent, posts=1)
        self.assertEqual(list(self.snapshot()), [self.day.isoformat()])

    def test_invalid_state_stays_untouched_and_filing_continues(self):
        for raw in (
            b'{"Private":',
            b'{"version":1,"days":{},"days":{}}',
            b'{"version":true,"days":{}}',
            b'{"version":1,"days":{"Private":{}}}',
            b'{"version":1,"days":{"2026-12-30":{"Private":{"jobs":1}}}}',
            b'{"version":1,"days":{"2026-12-30":{"sonarr-cloud":{"Private":1}}}}',
            b'{"version":1,"days":{"2026-12-30":{"sonarr-cloud":{"jobs":true}}}}',
            b'{"version":1,"days":{"2026-12-30":{"sonarr-cloud":{"jobs":-1}}}}',
            b"x" * (256 * 1024 + 1),
        ):
            self.path.write_bytes(raw)
            self.bridge.log.reset_mock()
            self.restart()
            with patch.object(threading.Thread, "start"):
                self.assertEqual(self.submit(1), (200, "Ok."))
            self.assertTrue(self.counts.degraded)
            self.bridge.log.assert_called_once_with("Bridge statistics degraded")
            self.assertEqual(self.cli(2), {"status": "degraded"})
            self.assertEqual(self.path.read_bytes(), raw)

    def test_missing_unsafe_and_replaced_state(self):
        outside = self.root / "Private"
        self.path.rename(outside)
        self.assertEqual(self.cli(2), {"status": "degraded"})
        self.assertFalse(self.path.exists())
        self.path.symlink_to(outside)
        self.counts.record(self.sab, posts=1)
        self.assertTrue(self.counts.degraded)
        self.restart()
        self.assertTrue(self.counts.degraded)
        self.assertTrue(self.path.is_symlink())
        self.assertEqual(self.cli(2), {"status": "degraded"})
        self.assertEqual(json.loads(outside.read_bytes())["days"], {})

    def test_atomic_statistics_failure_does_not_break_journals(self):
        b = self.bridge
        with patch.object(b.os, "replace", side_effect=OSError("Private")):
            self.counts.record(self.sab, posts=1)
        self.assertTrue(self.counts.degraded)
        self.assertEqual(self.snapshot(), {})
        self.assertFalse(list(self.root.glob(".stats-*")))
        with patch.object(threading.Thread, "start"):
            self.assertEqual(self.submit(2), (200, "Ok."))
        self.assertEqual(len(self.store.all()), 1)
        b.log.assert_called_once_with("Bridge statistics degraded")

    def test_sab_early_rejections_use_only_valid_categories(self):
        b = self.bridge
        request = {"mode": "addfile", "cat": self.sab, "apikey": self.usenet.key}
        self.handler.headers = {"Content-Length": str(b.NZB_LIMIT + 65537)}
        with patch.object(b, "usenet_ready", return_value=True):
            for field in ("cat", "apikey"):
                b.Bridge.sab(self.handler, "POST", {**request, field: "Private"})
            self.assertEqual(self.snapshot(), {})
            self.assertEqual(b.Bridge.sab(self.handler, "POST", request)[0], 413)
            self.handler.headers["Content-Length"] = "42"
            with self.usenet.uploads, self.usenet.uploads:
                self.assertEqual(b.Bridge.sab(self.handler, "POST", request)[0], 503)
        self.assertEqual(
            self.totals(self.sab), {"oversized_uploads": 1, "busy_uploads": 1}
        )
        self.assertFalse(self.counts.degraded)

    def test_torrent_retry_skips_uncommitted_failure_until_next_save(self):
        with patch.object(threading.Thread, "start"):
            self.submit(1, 2)
            for key in list(self.store.torrents):
                with (
                    patch.object(self.store, "save", side_effect=OSError),
                    self.assertRaises(OSError),
                ):
                    self.store.fail(self.store.torrents[key], "Private")
            self.submit(1)
            self.assertNotIn("retries", self.totals(self.torrent))
            self.submit(2)
            self.assertEqual(self.totals(self.torrent)["retries"], 1)

    def test_sab_retry_skips_uncommitted_failure_until_next_save(self):
        b = self.bridge

        def submit(data):
            with patch.object(threading.Thread, "start"):
                return self.usenet.add(self.sab, "Private.nzb", data)

        jobs = {payload: submit(payload) for payload in (b"one", b"two")}
        for payload, uid in jobs.items():
            with (
                patch.object(self.usenet, "save", side_effect=OSError),
                patch.object(b, "submit_nzb", side_effect=b.UnsupportedNZB("Private")),
            ):
                self.usenet.file(uid, payload)
        submit(b"one")
        self.assertNotIn("retries", self.totals(self.sab))
        submit(b"two")
        self.assertEqual(self.totals(self.sab)["retries"], 1)

    def test_replaced_malformed_file_never_overwritten_and_logging_is_best_effort(self):
        self.path.write_bytes(b"Private")
        with (
            patch.object(self.bridge, "log", side_effect=OSError("Private")),
            patch.object(threading.Thread, "start"),
        ):
            self.assertEqual(self.submit(1), (200, "Ok."))
        self.assertTrue(self.counts.degraded)
        self.assertEqual(self.path.read_bytes(), b"Private")

    def test_cli_ignores_server_settings_and_refuses_symlinked_parents(self):
        alias = self.root / "Private"
        alias.symlink_to(self.bridge.STATE_DIR.parent)
        with patch.object(self.bridge, "STATE_DIR", alias / self.root.name):
            self.assertEqual(self.cli(2), {"status": "degraded"})
        result = subprocess.run(
            [sys.executable, "-B", self.bridge.__file__, "--stats"],
            env={"STATE_DIR": str(self.bridge.STATE_DIR), "PORT": "Private"},
            capture_output=True,
            text=True,
            check=False,
            timeout=10,
        )
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, "")
        self.assertEqual(
            json.loads(result.stdout), {"status": "ok", "version": 1, "days": {}}
        )

    def test_poll_flush_failure_and_aggregate_validation(self):
        self.usenet.poll("queue", {})
        with patch.object(self.counts, "save", side_effect=OSError("Private")):
            self.timer.call_args.args[1]()
        self.assertTrue(self.counts.degraded)
        self.assertEqual(self.snapshot(), {})
        self.restart()
        self.bridge.count(self.sab, staged=3, held=2)
        self.bridge.count(self.sab, held=-1)
        self.assertTrue(self.counts.degraded)
        self.assertEqual(self.totals(self.sab), {"staged": 3, "held": 2})

    def test_bad_listener_port_is_rejected_before_startup(self):
        for port in ("Private", "65536"):
            with (
                patch.object(self.bridge, "PORT", port),
                self.assertRaisesRegex(SystemExit, "^Bridge listener unavailable$"),
            ):
                self.bridge.main([])
            self.assertFalse(self.bridge.LINK_ROOT.exists())

    def assert_slots_free(self):
        slots = self.usenet.slots
        self.assertTrue(slots.acquire(blocking=False))
        self.assertTrue(slots.acquire(blocking=False))
        self.assertFalse(slots.acquire(blocking=False))
        slots.release()
        slots.release()

    def test_sab_start_failure_leaves_no_job_to_recover(self):
        with (
            patch.object(threading.Thread, "start", side_effect=RuntimeError),
            self.assertRaises(RuntimeError),
        ):
            self.usenet.add(self.sab, "Private.nzb", b"data")
        self.assert_slots_free()
        self.assertEqual(self.usenet.jobs, {})
        self.restart()
        self.assertEqual(self.usenet.jobs, {})
        self.assertEqual(
            self.totals(self.sab), {"posts": 1, "items": 1, "admission_failed": 1}
        )

    def test_sab_save_failure_aborts_worker_and_returns_one_slot(self):
        workers = []
        start = threading.Thread.start

        def launch(worker):
            workers.append(worker)
            start(worker)

        with (
            patch.object(threading.Thread, "start", launch),
            patch.object(self.bridge, "submit_nzb") as submit,
            patch.object(self.usenet, "save", side_effect=OSError),
            patch.object(
                self.usenet.slots, "release", wraps=self.usenet.slots.release
            ) as release,
        ):
            with self.assertRaises(OSError):
                self.usenet.add(self.sab, "Private.nzb", b"data")
            self.assertEqual(len(workers), 1)
            workers[0].join(5)
            self.assertFalse(workers[0].is_alive())
            submit.assert_not_called()
            release.assert_called_once_with()
        self.assert_slots_free()
        self.restart()
        self.assertEqual(self.usenet.jobs, {})
        self.assertEqual(
            self.totals(self.sab), {"posts": 1, "items": 1, "admission_failed": 1}
        )

    def test_delayed_torrent_failure_counts_only_rows_that_commit(self):
        with patch.object(threading.Thread, "start"):
            self.submit(1, 2, 3)
            for job in list(self.store.torrents.values()):
                with (
                    patch.object(self.store, "save", side_effect=OSError),
                    self.assertRaises(OSError),
                ):
                    self.store.fail(job, "Private")
            self.assertNotIn("failed", self.totals(self.torrent))
            self.submit(1)  # Replaces the first failed row and saves the other two.
            self.assertEqual(self.totals(self.torrent)["failed"], 2)
            self.submit(4)
            self.assertEqual(self.totals(self.torrent)["failed"], 2)
            with (
                patch.object(self.store, "save", side_effect=OSError),
                self.assertRaises(OSError),
            ):
                self.store.fail(self.store.torrents[f"{4:040x}"], "Private")
            self.store.remove(f"{4:040x}")
            self.submit(5)
            self.assertEqual(self.totals(self.torrent)["failed"], 2)

    def test_delayed_sab_outcomes_count_only_rows_that_commit(self):
        b = self.bridge
        with patch.object(threading.Thread, "start"):
            ids = [
                self.usenet.add(self.sab, "Private.nzb", data)
                for data in (b"one", b"two")
            ]
        with (
            patch.object(self.usenet, "save", side_effect=OSError),
            patch.object(
                b,
                "submit_nzb",
                side_effect=[b.UnsupportedNZB("Private"), OSError("Private")],
            ),
        ):
            for uid in ids:
                self.usenet.file(uid, b"data")
        self.assertEqual(self.totals(self.sab), {"posts": 2, "items": 2, "jobs": 2})
        with patch.object(threading.Thread, "start"):
            third = self.usenet.add(self.sab, "Private.nzb", b"three")
        self.assertEqual(
            self.totals(self.sab),
            {"posts": 3, "items": 3, "jobs": 3, "rejected": 1, "held": 1},
        )
        with (
            patch.object(self.usenet, "save", side_effect=OSError),
            patch.object(b, "submit_nzb", side_effect=b.UnsupportedNZB("Private")),
        ):
            self.usenet.file(third, b"three")
        self.usenet.remove({"value": third})
        self.restart()
        self.assertEqual(self.totals(self.sab)["rejected"], 1)
        self.assertEqual(self.totals(self.sab)["held"], 1)

    def test_cli_retries_detached_snapshot_but_rejects_hardlinks(self):
        fstat = os.fstat
        calls = []

        def replace_before_stat(fd):
            if not calls:
                replacement = self.root / "replacement"
                replacement.write_bytes(self.path.read_bytes())
                replacement.replace(self.path)
            info = fstat(fd)
            calls.append(info.st_nlink)
            return info

        with patch.object(os, "fstat", side_effect=replace_before_stat):
            self.assertEqual(self.cli()["status"], "ok")
        self.assertEqual(calls, [0, 1])
        (self.root / "Private").hardlink_to(self.path)
        self.assertEqual(self.cli(2), {"status": "degraded"})

    def test_cli_detached_snapshot_retries_are_bounded(self):
        detached = SimpleNamespace(st_mode=stat.S_IFREG, st_nlink=0)
        with patch.object(os, "fstat", side_effect=[detached] * 3) as fstat:
            self.assertEqual(self.cli(2), {"status": "degraded"})
            self.assertEqual(fstat.call_count, 3)
