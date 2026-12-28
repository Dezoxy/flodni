"""Control real filing worker turnover with gates instead of timing a network."""

import contextlib
import json
import os
import queue
import threading
import time
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_journal_durability import fail_sync

FLAG = "BRIDGE_TORRENT_FAIRNESS"
MOVIE = "radarr-cloud"
TV = "sonarr-cloud"
OK = (200, "Ok.", {})
BUSY = (503, "busy", {"headers": [("Retry-After", "5")]})


def key(number):
    return f"{number:040x}"


class FilingFairness(LocalBridgeTest):
    @contextlib.contextmanager
    def pool(self, setting="1", case="fixture"):
        with patch.dict(os.environ, {} if setting is None else {FLAG: setting}):
            b = self.load_bridge()
        self.store = b.Store(self.root / f"{case}-{setting}.json")
        self.starts = queue.Queue()
        self.workers = []
        closing = threading.Event()
        gates = []
        stalled = []
        thread = threading.Thread

        def launch(**options):
            worker = thread(**options)
            self.workers.append(worker)
            return worker

        def file(store, job, data, magnet):
            gate = threading.Event()
            gates.append(gate)
            self.starts.put((job, gate, threading.current_thread()))
            if not closing.is_set() and not gate.wait(10):
                stalled.append(job)

        self.handler = SimpleNamespace(
            store=self.store,
            reply=lambda body, status=200, **opts: (status, body, opts),
        )
        self.b = b
        with (
            patch.object(b, "file_torrent", file),
            patch.object(b.threading, "Thread", side_effect=launch),
            patch.object(b, "time", wraps=time) as clock,
        ):
            clock.sleep.return_value = None
            try:
                yield
            finally:
                closing.set()
                for gate in gates:
                    gate.set()
                for worker in self.workers:
                    worker.join(5)
                    self.assertFalse(worker.is_alive())
                self.assertFalse(stalled)
                self.assertFalse(self.store.running)
                self.assertEqual(self.store.workers, 0)
        self.assertFalse(self.store.pending)
        self.assertTrue(self.starts.empty())

    def add(self, category, *numbers, expected=OK):
        urls = "\n".join(f"magnet:?xt=urn:btih:{key(n)}" for n in numbers)
        result = self.b.Bridge.add(
            self.handler, {"category": category, "urls": urls}, []
        )
        self.assertEqual(result, expected)
        with self.store.lock:
            self.assertLessEqual(len(self.store.running) + len(self.store.pending), 8)
            self.assertLessEqual(self.store.workers, 4)

    def take(self, number):
        try:
            job, gate, worker = self.starts.get(timeout=3)
        except queue.Empty:
            self.fail("eligible job was not dispatched")
        self.assertEqual(job["hash"], key(number))
        self.assertIs(job, self.store.torrents[key(number)])
        return gate, worker

    def fill(self, category):
        # Establish the dispatch order before releasing any worker. Callbacks
        # on different threads need not begin in lock acquisition order.
        active = {}
        for number in range(1, 5):
            self.add(category, number)
            active[number] = self.take(number)
        self.assertEqual(len(self.store.running), 4)
        return active

    def test_sustained_contention_in_both_directions(self):
        for first, other in ((MOVIE, TV), (TV, MOVIE)):
            for mode in (None, "0", "1"):
                with self.subTest(first=first, mode=mode), self.pool(mode, first):
                    live = self.fill(first)
                    self.add(first, 5, 6, 7)
                    self.add(other, 8)
                    self.add(other, 5, 8)  # Duplicates at capacity keep their owners.
                    self.add(
                        other,
                        9,
                        expected=BUSY,
                    )
                    pending = {first: [5, 6, 7], other: [8]}
                    gate, _ = live[2]
                    # Refill the chosen category at every dispatch. The same
                    # three-to-one backlog is maintained for 24 turns.
                    order = (
                        [other, first] * 12
                        if mode == "1"
                        else [first, first, first, other] * 6
                    )
                    for number, category in enumerate(order, 9):
                        gate.set()
                        gate, _ = self.take(pending[category].pop(0))
                        self.add(category, number)
                        pending[category].append(number)
                    tail = (
                        [other, first, first, first]
                        if mode == "1"
                        else [first, first, first, other]
                    )
                    for category in tail:
                        gate.set()
                        gate, _ = self.take(pending[category].pop(0))
                    self.assertEqual(len(self.workers), 4)

    def test_late_arrival_and_phase_reversal_without_reserved_workers(self):
        with self.pool():
            active = self.fill(MOVIE)
            self.add(TV, 5, 6, 7, 8)
            for old, new in zip((3, 1, 4, 2), range(5, 9), strict=True):
                active[old][0].set()
                active[new] = self.take(new)
            self.assertEqual(len(self.store.running), 4)
            self.add(TV, 9, 10, 11)
            self.add(MOVIE, 12)
            for old, new in ((8, 12), (6, 9), (7, 10), (5, 11)):
                active[old][0].set()
                active[new] = self.take(new)
            # The last dispatch was TV. Completing that worker and then
            # another TV worker must still alternate across the whole pool.
            self.add(MOVIE, 13, 14)
            self.add(TV, 15, 16)
            for old, new in ((11, 13), (10, 15), (12, 14), (9, 16)):
                active[old][0].set()
                self.take(new)

    def test_regrab_waits_for_old_worker_and_skips_no_other_ready_work(self):
        with self.pool():
            active = self.fill(MOVIE)
            old = self.store.torrents[key(1)]
            self.store.remove(key(1))
            self.add(TV, 1)
            self.add(MOVIE, 5)
            self.add(TV, 6)
            self.add(MOVIE, 7)
            self.add(MOVIE, 8, expected=BUSY)
            self.assertFalse(self.store.fail(old, "late"))
            for release, number in ((3, 6), (2, 5), (4, 7)):
                active[release][0].set()
                active[number] = self.take(number)
            # Only the blocked replacement remains. One worker must exit.
            gate, worker = active[5]
            gate.set()
            worker.join(5)
            self.assertFalse(worker.is_alive())
            self.assertEqual(list(self.store.pending), [key(1)])
            active[1][0].set()
            self.take(1)
            self.assertIsNot(old, self.store.torrents[key(1)])
            self.assertEqual(self.store.get(key(1))["category"], TV)

    def test_write_pause_cancels_both_categories_without_late_dispatch(self):
        with self.pool():
            self.fill(TV)
            self.add(TV, 5, 6)
            self.add(MOVIE, 7, 8)
            with fail_sync(), self.assertRaises(self.b.JournalPublished):
                self.store.remove(key(6))
            self.assertTrue(self.store.paused)
            with self.assertRaises(self.b.JournalPaused):
                self.add(MOVIE, 9)
            self.assertEqual(
                self.store.torrents, json.loads(self.store.path.read_bytes())
            )

    def test_invalid_fairness_fails_before_recovery_and_leaves_cli_available(self):
        for bad in ("", "true", " 1", "1 ", "2"):
            with patch.dict(os.environ, {FLAG: bad}):
                b = self.load_bridge()
                with (
                    patch.object(b, "start_server", side_effect=AssertionError),
                    self.assertRaisesRegex(SystemExit, f"^Invalid {FLAG} setting$"),
                ):
                    b.main([])
                with patch.object(b, "show_counts") as show:
                    b.main(["--stats"])
                    show.assert_called_once_with()
        self.assertFalse(list(self.root.iterdir()))

    def test_shutdown_leaves_unstarted_jobs_for_normal_interruption_recovery(self):
        with patch.dict(os.environ, {FLAG: "1"}):
            b = self.load_bridge()
            (self.root / "cloud-bridge-password").write_text("synthetic")

            # Block only the filing workers. The submission writer must
            # start before serve_forever and flush its own descriptor on exit.
            @patch.object(b.threading.Thread, "start")
            def stop(launch):
                for n, category in enumerate((TV, MOVIE), 1):
                    self.assertTrue(
                        b.Bridge.store.claim(
                            [(key(n), "Synthetic", None, None)], category
                        )
                    )
                self.assertEqual(launch.call_count, 2)
                self.assertEqual(set(b.Bridge.store.pending), {key(1), key(2)})
                raise b._StopServing

            with (
                patch.object(b, "BridgeServer") as server,
                patch.object(b.time, "sleep"),
            ):
                server.return_value.serve_forever.side_effect = stop
                try:
                    b.main([])
                finally:
                    os.close(b.Bridge.counts.directory)
                server.return_value.server_close.assert_called_once()
            self.assertTrue((self.root / b.SUBMISSION_FILE).is_file())
            rows = json.loads((self.root / "torrents.json").read_bytes())
            self.assertEqual(len(rows), 2)
            for job in rows.values():
                self.assertEqual(
                    job.keys(), b.Store.new_job(key(1), "Synthetic", TV).keys()
                )
                self.assertEqual(job["state"], "metaDL")
            b.Bridge.counts = b.Bridge.submissions = None
            with patch.object(b.threading.Thread, "start") as launch:
                store = b.Store(self.root / "torrents.json")
                launch.assert_not_called()
            self.assertFalse(store.pending)
            self.assertEqual(
                [j["message"] for j in store.all()], [b.TORRENT_INTERRUPTED] * 2
            )
