"""Opt-in history observations with temporary journals and synthetic clients."""

import contextlib
import io
import json
import os
import threading
import time
from datetime import date, timedelta
from unittest.mock import Mock, patch

from test_bridge import LocalBridgeTest
from test_client_history import (
    GRAB,
    IMPORT,
    NZB,
    TORRENT,
    outcome,
    page,
    row,
    staged_nzb,
    staged_torrent,
)
from test_dashboard_api import free_port


class HistoryWiringChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.bridge.STATE_DIR = self.root.resolve()
        self.clock = self.enterContext(patch.object(self.bridge, "time", wraps=time))
        self.clock.sleep.return_value = None
        self.path = self.root / "stats.json"
        (self.root / "cloud-bridge-password").write_text("synthetic")
        (self.root / "cloud-bridge-usenet-key").write_text("b" * 32)
        os.environ["FLODNI_USENET_ENABLED"] = "1"

    def boot(self, action):
        b = self.bridge
        with patch.object(b, "BridgeServer") as server:
            server.return_value.serve_forever.side_effect = action
            try:
                b.main([])
            finally:
                # The actual process keeps its writer lock until it exits.
                if server.return_value.serve_forever.called:
                    os.close(b.Bridge.counts.directory)
            server.return_value.server_close.assert_called_once_with()

    def test_default_and_explicit_off_never_start_an_observer(self):
        b = self.bridge
        with patch.object(b, "ClientHistoryObserver") as observer:
            self.boot(lambda: self.assertIsNone(b.Bridge.history))
            os.environ["BRIDGE_CLIENT_HISTORY"] = "0"
            self.boot(lambda: self.assertIsNone(b.Bridge.history))
            observer.assert_not_called()

    def test_queue_requires_history_and_its_own_explicit_opt_in(self):
        for history, setting in (("0", "1"), ("1", "yes"), ("1", "")):
            os.environ.update(
                BRIDGE_CLIENT_HISTORY=history, BRIDGE_CLIENT_QUEUE=setting
            )
            with (
                patch.object(self.bridge, "start_server", side_effect=AssertionError),
                self.assertRaisesRegex(SystemExit, "BRIDGE_CLIENT_QUEUE"),
            ):
                self.bridge.main([])
        self.assertFalse(self.path.exists())
        for setting in (None, "0", "1"):
            os.environ["BRIDGE_CLIENT_HISTORY"] = "1"
            if setting is None:
                del os.environ["BRIDGE_CLIENT_QUEUE"]
            else:
                os.environ["BRIDGE_CLIENT_QUEUE"] = setting
            with patch.object(self.bridge, "ClientHistoryObserver") as start:
                self.boot(lambda: None)
                self.assertEqual(
                    start.call_args.kwargs.get("queue_checks", False), setting == "1"
                )

    def test_bad_setting_aborts_before_recovery_and_does_not_affect_cli(self):
        b = self.bridge
        for invalid in ("", "Private", "true", "1 ", "2"):
            os.environ["BRIDGE_CLIENT_HISTORY"] = invalid
            with (
                patch.object(
                    b, "start_server", side_effect=AssertionError("unexpected startup")
                ),
                self.assertRaisesRegex(
                    SystemExit, "^Invalid BRIDGE_CLIENT_HISTORY setting$"
                ),
            ):
                b.main([])
        self.assertFalse(self.path.exists())
        self.assertFalse(b.LINK_ROOT.exists())
        with patch.object(b, "show_counts") as show:
            b.main(["--stats"])
            show.assert_called_once_with()

    def test_start_failure_closes_listener_and_unwind_stops_worker(self):
        b = self.bridge
        os.environ["BRIDGE_CLIENT_HISTORY"] = "1"
        with (
            patch.object(b, "BridgeServer") as server,
            patch.object(
                b.ClientHistoryObserver, "start", side_effect=RuntimeError("Private")
            ),
            self.assertRaisesRegex(SystemExit, "^Bridge client history unavailable$"),
        ):
            b.main([])
        server.return_value.server_close.assert_called_once_with()
        server.return_value.serve_forever.assert_not_called()
        b.log.assert_not_called()
        self.assertIsNone(b.Bridge.history)
        workers = []

        def interrupt():
            b.log.assert_called_once_with(f"Bridge listening on port {b.bridge_port()}")
            workers.append(b.Bridge.history._worker)
            self.assertTrue(workers[0].is_alive())
            raise KeyboardInterrupt

        with self.assertRaises(KeyboardInterrupt):
            self.boot(interrupt)
        self.assertFalse(workers[0].is_alive())
        self.assertIsNone(b.Bridge.history)

    def test_status_and_history_start_together_and_unwind_in_order(self):
        b = self.bridge
        os.environ["BRIDGE_CLIENT_HISTORY"] = "1"
        os.environ["BRIDGE_UI_PORT"] = str(free_port())
        os.environ["BRIDGE_DASHBOARD_API"] = "1"
        (self.root / "bridge-dashboard-token").write_text("T" * 32)

        # A failed status bind must not start a history worker or claim readiness.
        with (
            patch.object(b, "BridgeServer") as api,
            patch.object(b, "StatusServer", side_effect=OSError("Private")),
            patch.object(
                b.ClientHistoryObserver,
                "start",
                side_effect=AssertionError("premature history startup"),
            ) as start,
            self.assertRaisesRegex(SystemExit, "^Bridge status listener unavailable$"),
        ):
            b.main([])
        start.assert_not_called()
        api.return_value.serve_forever.assert_not_called()
        api.return_value.server_close.assert_called_once_with()
        b.log.assert_not_called()

        listeners = []
        status_server = b.StatusServer

        def bind(*args):
            listener = status_server(*args)
            listeners.append(listener)
            return listener

        def fail_start():
            b.log.assert_not_called()
            self.assertGreaterEqual(listeners[-1].fileno(), 0)
            raise RuntimeError("Private")

        self.enterContext(patch.object(b, "StatusServer", side_effect=bind))
        with (
            patch.object(b, "BridgeServer") as api,
            patch.object(b.ClientHistoryObserver, "start", side_effect=fail_start),
            self.assertRaisesRegex(SystemExit, "^Bridge client history unavailable$"),
        ):
            b.main([])
        api.return_value.serve_forever.assert_not_called()
        api.return_value.server_close.assert_called_once_with()
        self.assertEqual(listeners[-1].fileno(), -1)
        self.assertIsNone(b.Bridge.history)
        b.log.assert_not_called()

        workers = []

        def serve():
            self.assertGreaterEqual(listeners[-1].fileno(), 0)
            self.assertIs(listeners[-1].store, b.Bridge.store)
            self.assertIs(listeners[-1].usenet, b.Bridge.usenet)
            workers.append(b.Bridge.history._worker)
            self.assertTrue(workers[0].is_alive())
            b.log.assert_called_once_with(f"Bridge listening on port {b.bridge_port()}")

        self.boot(serve)
        self.assertFalse(workers[0].is_alive())
        self.assertEqual(listeners[-1].fileno(), -1)
        self.assertIsNone(b.Bridge.history)
        b.log.assert_called_once_with(f"Bridge listening on port {b.bridge_port()}")

    def test_shutdown_stops_observer_even_if_listener_cleanup_fails(self):
        b = self.bridge
        os.environ["BRIDGE_CLIENT_HISTORY"] = "1"
        with patch.object(b, "BridgeServer") as server:
            server.return_value.server_close.side_effect = OSError("Private")
            try:
                with self.assertRaises(OSError):
                    b.main([])
                self.assertIsNone(b.Bridge.history)
            finally:
                if b.Bridge.history is not None:
                    b.Bridge.history.close()
                os.close(b.Bridge.counts.directory)

    def test_real_listener_deletes_while_live_check_waits_and_counts_one_final(self):
        b = self.bridge
        os.environ["BRIDGE_CLIENT_HISTORY"] = "1"
        job = dict(
            staged_torrent(),
            name="Synthetic",
            size=1,
            progress=1,
            completion_on=100,
            message="",
            content_path=str(b.LINK_ROOT / "radarr-cloud" / "Synthetic"),
            files=[{"name": "Sample.mkv", "size": 1}],
        )
        (self.root / "torrents.json").write_text(json.dumps({TORRENT: job}))
        server = b.BridgeServer(("127.0.0.1", 0), b.Bridge)
        self.addCleanup(server.server_close)
        run = server.serve_forever
        started, release = threading.Event(), threading.Event()
        checks = []
        self.clock.time.return_value = 200.25

        def lookup(*args, **kwargs):
            checks.append(
                (
                    b.Bridge.store.lock.locked(),
                    b.Bridge.usenet.lock.locked(),
                    kwargs["final"],
                    kwargs["observed_at"],
                )
            )
            started.set()
            release.wait(5)
            return outcome("imported", 1, 1)

        def exercise():
            worker = threading.Thread(
                target=run, kwargs={"poll_interval": 0.01}, daemon=True
            )
            worker.start()
            try:
                self.assertTrue(started.wait(3))
                b.Bridge.sessions.add("synthetic")
                req = b.urllib.request.Request(
                    f"http://127.0.0.1:{server.server_port}/api/v2/torrents/delete",
                    data=f"hashes={TORRENT}".encode(),
                    headers={"Cookie": "SID=synthetic"},
                )
                for _ in range(2):
                    with b.HTTP.open(req, timeout=2) as response:
                        self.assertEqual(response.status, 200)
                self.assertEqual(
                    json.loads((self.root / "torrents.json").read_text()), {}
                )
                self.assertEqual(json.loads(self.path.read_text())["days"], {})
            finally:
                release.set()
                server.shutdown()
                worker.join(3)

        with (
            patch.object(b, "BridgeServer", return_value=server),
            patch.object(server, "serve_forever", side_effect=exercise),
            patch.object(b, "client_history", side_effect=lookup),
        ):
            try:
                b.main([])
            finally:
                os.close(b.Bridge.counts.directory)
        self.assertEqual(
            checks, [(False, False, False, 200.25), (False, False, True, 200.25)]
        )
        self.clock.sleep.assert_called_once_with(0.75)
        self.assertIsNone(b.Bridge.history)
        self.assertEqual(server.fileno(), -1)
        self.assertEqual(
            json.loads(self.path.read_text())["days"][b.stats_day().isoformat()][
                "radarr-cloud"
            ],
            {
                "client_imported_jobs": 1,
                "client_grabbed_rows": 1,
                "client_imported_rows": 1,
            },
        )

    def test_live_and_restart_polls_do_not_count_season_until_durable_removal(self):
        b = self.bridge
        os.environ["BRIDGE_CLIENT_HISTORY"] = "1"
        job = dict(
            staged_nzb(),
            nzo_id=NZB,
            digest="d" * 64,
            name="Private",
            bytes=5,
            fail_message="",
        )
        (self.root / "usenet.json").write_text(json.dumps({NZB: job}))
        day = date(2026, 1, 1)
        evidence = page(
            row(1, GRAB), row(2, GRAB, 2), row(3, IMPORT), row(4, IMPORT, 2)
        )

        def lookup(category, identifier, *, retry_wait, **kwargs):
            return b.classify_client_history(category, identifier, evidence, **kwargs)

        def poll():
            current = b.Bridge.usenet.jobs[NZB]
            deadline = time.monotonic() + 3
            while (
                b.Bridge.history.outcome(current) != "imported"
                and time.monotonic() < deadline
            ):
                time.sleep(0.005)
            self.assertEqual(b.Bridge.history.outcome(current), "imported")
            self.assertEqual(json.loads(self.path.read_bytes())["days"], {})

        def remove():
            nonlocal day
            poll()
            day += timedelta(days=1)
            for _ in range(2):
                b.Bridge.usenet.remove({"value": NZB})

        with (
            patch.object(b, "stats_day", side_effect=lambda: day),
            patch.object(b, "client_history", side_effect=lookup) as history,
        ):
            self.boot(poll)
            self.boot(remove)
            self.boot(lambda: self.assertEqual(b.Bridge.usenet.jobs, {}))
            self.assertEqual(history.call_count, 3)
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                b.main(["--stats"])
        expected = {
            "client_imported_jobs": 1,
            "client_grabbed_rows": 2,
            "client_imported_rows": 2,
        }
        self.assertEqual(
            json.loads(out.getvalue())["days"],
            {day.isoformat(): {"sonarr-usenet": expected}},
        )
        for private in (NZB, "Private", "private fixture", job["digest"]):
            self.assertNotIn(
                private,
                out.getvalue() + self.path.read_text() + repr(b.log.call_args_list),
            )

    def test_only_durable_deletions_notify_once_after_unlock_at_original_cutoff(self):
        b = self.bridge

        def serve():
            store, usenet = b.Bridge.store, b.Bridge.usenet
            job = dict(staged_torrent(), content_path="fixture")
            store.persist(TORRENT, job)
            held = staged_nzb(3, "Paused")
            uid = held["nzo_id"]
            usenet.jobs[uid] = held
            observer = b.Bridge.history = Mock()
            calls = []

            def removed(job, *, observed_at):
                self.assertFalse(store.lock.locked())
                self.assertFalse(usenet.lock.locked())
                calls.append((job, observed_at))

            observer.removed.side_effect = removed
            usenet.remove({"value": uid, "category": "radarr-usenet"})
            for source, remove in (
                (store, lambda: store.remove(TORRENT)),
                (usenet, lambda: usenet.remove({"value": uid})),
            ):
                with (
                    patch.object(source, "save", side_effect=OSError("Private")),
                    self.assertRaises(OSError),
                ):
                    remove()
            self.assertEqual(calls, [])
            with patch.object(b.time, "time", return_value=123) as clock:

                def cleanup(*args):
                    clock.return_value = 999
                    raise OSError("Private")

                with patch.object(b, "unlink_torrent_folder", side_effect=cleanup):
                    store.remove(TORRENT, delete_files=True)
                store.remove(TORRENT)
                clock.return_value = 456
                with patch.object(b, "job_links", side_effect=cleanup):
                    usenet.remove({"value": uid})
                usenet.remove({"value": uid})
                self.assertEqual(calls, [(job, 123), (held, 456)])
                retry = dict(staged_torrent("error"))
                store.persist(TORRENT, retry)
                store.remove(TORRENT)
                self.assertIs(calls[-1][0], retry)
                self.assertEqual(len(calls), 3)
            b.Bridge.history = None

        self.boot(serve)

    def test_bounded_scan_uses_original_staged_rows_across_both_journals(self):
        b = self.bridge

        def serve():
            first, mid, last = staged_torrent(), staged_nzb(), staged_nzb(2)
            b.Bridge.store.torrents = {TORRENT: first, "other": staged_torrent("error")}
            b.Bridge.usenet.jobs = {
                "first": mid,
                "second": last,
                "held": staged_nzb(3, "Paused"),
            }
            self.assertIs(b.staged_jobs(0, 1)[0], first)
            self.assertEqual(b.staged_jobs(1, 2), [None, mid])
            self.assertIs(b.staged_jobs(2, 1)[0], mid)
            self.assertIs(b.staged_jobs(3, 1)[0], last)
            self.assertEqual(b.staged_jobs(4, 8), [None])
            self.assertEqual(b.staged_jobs(5, 8), [])
            b.Bridge.usenet = None
            self.assertEqual(b.staged_jobs(2, 8), [])

        self.boot(serve)

    def test_only_allowlisted_positive_counters_retained_on_observation_day(self):
        b = self.bridge
        day = date(2026, 1, 1)

        def serve():
            nonlocal day
            for _ in range(30):
                day += timedelta(days=1)
                b.count_client_history(
                    "sonarr-cloud", outcome("unknown"), jobs=1, overflow=False
                )
            day += timedelta(days=1)
            for category in (*b.CATEGORIES, *b.USENET_CATEGORIES):
                for code in (
                    "imported",
                    "mixed",
                    "partial",
                    "unknown",
                    "failed",
                    "unavailable",
                ):
                    b.count_client_history(
                        category, outcome(code), jobs=1, overflow=False
                    )
                b.count_client_history(
                    category, outcome("unavailable"), jobs=3, overflow=True
                )
                b.count_client_history(
                    category, outcome("mixed", 2, 1, 1), jobs=1, overflow=False
                )
            self.assertFalse(b.Bridge.counts.degraded)
            self.assertFalse(
                b.valid_counts("unknown-usenet", {"client_failed_jobs": 1})
            )
            self.assertFalse(b.valid_counts("sonarr-cloud", {"client_private_jobs": 1}))

        with patch.object(b, "stats_day", side_effect=lambda: day):
            self.boot(serve)
            self.boot(lambda: self.assertFalse(b.Bridge.counts.degraded))
        days = json.loads(self.path.read_text())["days"]
        self.assertEqual(len(days), 30)
        self.assertNotIn("2026-01-02", days)
        self.assertEqual(
            days[day.isoformat()]["radarr-cloud"],
            {
                "client_imported_jobs": 1,
                "client_mixed_jobs": 2,
                "client_partial_jobs": 1,
                "client_unknown_jobs": 1,
                "client_failed_jobs": 1,
                "client_unavailable_jobs": 4,
                "client_overflow_jobs": 3,
                "client_grabbed_rows": 2,
                "client_imported_rows": 1,
                "client_failed_rows": 1,
            },
        )

    def test_unavailable_history_and_stats_errors_leave_deletion_committed(self):
        b = self.bridge
        os.environ["BRIDGE_CLIENT_HISTORY"] = "1"

        def serve():
            store = b.Bridge.store
            store.persist(TORRENT, staged_torrent("error"))
            store.remove(TORRENT)

        self.boot(serve)
        self.assertEqual(
            json.loads(self.path.read_text())["days"][b.stats_day().isoformat()][
                "radarr-cloud"
            ],
            {"client_unavailable_jobs": 1},
        )
        previous = self.path.read_bytes()
        with patch.object(b.DailyCounts, "save", side_effect=OSError("Private")):
            self.boot(serve)
        self.assertEqual(self.path.read_bytes(), previous)
        self.assertEqual(json.loads((self.root / "torrents.json").read_bytes()), {})
        self.assertTrue(b.Bridge.counts.degraded)
        self.assertNotIn("Private", repr(b.log.call_args_list))
