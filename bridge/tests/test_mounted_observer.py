"""Observe synthetic Core headers after staging, without accessing media."""

import io
import json
import os
import threading
import urllib.error
from email.message import Message
from unittest.mock import call, patch

from test_bridge import LocalBridgeTest
from test_readiness_checks import HASH, pack
from test_torrent_alias import encode


class Response(io.BytesIO):
    def __init__(self, data, status=200, length=None):
        super().__init__(data)
        self.status = status
        self.headers = Message()
        if length is not None:
            self.headers["Content-Length"] = str(length)


class MountedRequestChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.bridge.FLODNI_TOKEN_FILE.write_text("synthetic")
        self.target = {
            "hash": HASH,
            "file_index": 1,
            "size": 32768,
            "fuse_path": pack()["files"][0]["fuse_path"],
        }
        self.open = self.enterContext(patch.object(self.bridge.HTTP, "open"))

    def test_exact_request_and_fixed_outcomes(self):
        for result in ("sampled", "mismatch", "unavailable", "timeout", "busy"):
            data = json.dumps({"outcome": result}).encode()
            self.open.return_value = Response(data, length=len(data))
            self.assertEqual(self.bridge.mounted_header(self.target), result)
            (req,) = self.open.call_args.args
            self.assertEqual(
                req.full_url, self.bridge.FLODNI_URL + "/api/library/readiness"
            )
            self.assertEqual(req.get_method(), "POST")
            self.assertEqual(req.get_header("Authorization"), "Bearer synthetic")
            self.assertEqual(json.loads(req.data), self.target)
            self.assertEqual(self.open.call_args.kwargs, {"timeout": 7})
            self.assertTrue(self.open.return_value.closed)

    def test_only_one_known_reason_on_valid_unavailable_response(self):
        for outcome, values, expected in (
            ("unavailable", ["playback_guard"], "playback_guard"),
            ("unavailable", ["missing_header"], "missing_header"),
            ("unavailable", ["helper_failure"], "helper_failure"),
            ("unavailable", ["helper_failure", "helper_failure"], "unavailable"),
            ("unavailable", ["missing_header, helper_failure"], "unavailable"),
            ("unavailable", ["private"], "unavailable"),
            ("unavailable", ["PLAYBACK_GUARD"], "unavailable"),
            ("missing_header", ["helper_failure"], "unavailable"),
            ("timeout", ["missing_header"], "timeout"),
            ("mismatch", ["helper_failure"], "mismatch"),
            ("sampled", ["playback_guard"], "sampled"),
            ("busy", ["missing_header"], "busy"),
        ):
            with self.subTest(outcome=outcome, values=values):
                response = Response(json.dumps({"outcome": outcome}).encode())
                for value in values:
                    response.headers["X-Flodni-Readiness-Reason"] = value
                self.open.return_value = response
                self.assertEqual(self.bridge.mounted_header(self.target), expected)
        bad = Response(b'{"outcome":"sampled","outcome":"unavailable"}')
        bad.headers["X-Flodni-Readiness-Reason"] = "missing_header"
        self.open.return_value = bad
        self.assertEqual(self.bridge.mounted_header(self.target), "unavailable")
        self.bridge.log.assert_not_called()

    def test_reject_ambiguous_malformed_or_partial_responses(self):
        ok = b'{"outcome":"sampled"}'
        for response in (
            Response(ok, 201),
            Response(ok, 302),
            Response(ok, length=len(ok) + 1),
            Response(ok, length=-1),
            Response(ok + b" " * 1024),
            Response(b""),
            Response(b"null"),
            Response(b'{"outcome":"private"}'),
            Response(b'{"outcome":"sampled","extra":0}'),
            Response(b'{"outcome":"busy","outcome":"sampled"}'),
            Response(b'{"outcome":["sampled"]}'),
            Response(b"[]"),
            Response(ok + b"{}"),
        ):
            self.open.return_value = response
            self.assertEqual(self.bridge.mounted_header(self.target), "unavailable")
            self.assertTrue(response.closed)
        self.bridge.log.assert_not_called()

    def test_missing_auth_redirect_and_timeout_are_inconclusive(self):
        b = self.bridge
        with patch.object(b, "flodni_auth", return_value={}):
            self.assertEqual(b.mounted_header(self.target), "unavailable")
        self.open.assert_not_called()
        response = Response(b"private")
        self.open.side_effect = urllib.error.HTTPError(
            "private", 302, "private", {}, response
        )
        self.assertEqual(b.mounted_header(self.target), "unavailable")
        self.assertTrue(response.closed)
        self.open.side_effect = TimeoutError("private")
        self.assertEqual(b.mounted_header(self.target), "timeout")
        self.open.side_effect = urllib.error.URLError(TimeoutError("private"))
        self.assertEqual(b.mounted_header(self.target), "timeout")
        b.log.assert_not_called()

    def test_deadline_and_ambiguous_framing_cannot_yield_sampled(self):
        body = b'{"outcome":"sampled"}'
        self.open.return_value = Response(body)
        with patch.object(self.bridge.time, "monotonic", side_effect=[0, 6, 7]):
            self.assertEqual(self.bridge.mounted_header(self.target), "timeout")
        for header, value in (
            ("Content-Length", str(len(body))),
            ("Transfer-Encoding", "chunked"),
        ):
            response = Response(body, length=len(body))
            response.headers[header] = value
            self.open.return_value = response
            self.assertEqual(self.bridge.mounted_header(self.target), "unavailable")


class MountedStartupChecks(LocalBridgeTest):
    def boot(self, bridge):
        (self.root / "cloud-bridge-password").write_text("synthetic")
        with patch.object(bridge, "BridgeServer") as server:
            try:
                bridge.main([])
            finally:
                if server.return_value.serve_forever.called:
                    os.close(bridge.Bridge.counts.directory)
            server.return_value.serve_forever.assert_called_once_with()
        return bridge.Bridge.store.readiness

    def test_only_mounted_starts_workers_and_shutdown_stops_them(self):
        for mode in ("0", "observe", "mounted"):
            with patch.dict(os.environ, {"BRIDGE_TORRENT_READINESS": mode}):
                bridge = self.load_bridge()
            checks = self.boot(bridge)
            if mode != "mounted":
                self.assertIsNone(checks)
            else:
                self.assertEqual(len(checks.workers), 2)
                self.assertTrue(
                    all(w.ident and not w.is_alive() for w in checks.workers)
                )

    def test_worker_start_failure_leaves_client_running(self):
        bridge = self.bridge
        bridge.TORRENT_READINESS = "mounted"
        with patch.object(
            bridge.threading.Thread, "start", side_effect=RuntimeError("private")
        ):
            self.assertIsNone(self.boot(bridge))
        bridge.log.assert_any_call("Torrent mounted observer unavailable")


class MountedObserverChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        b = self.bridge
        b.TORRENT_READINESS = "mounted"
        b.LINK_ROOT.mkdir()
        self.journal = self.root / "torrents.json"
        self.store = b.Store(self.journal)
        self.enterContext(
            patch.object(b, "library_request", return_value={"type": "tv"})
        )
        self.read = self.enterContext(
            patch.object(b, "mounted_header", return_value="sampled")
        )
        self.now = 10
        self.checks = self.enterContext(
            b.MountedObserver(self.store, clock=lambda: self.now)
        )
        self.store.readiness = self.checks

    def file(self, key=HASH, count=1, *, torrent=None, mutation=None):
        answer = pack(count)
        answer["hash"] = key
        for file in answer["files"]:
            file["fuse_path"] = file["fuse_path"].replace(HASH[:8], key[:8])
        if mutation:
            mutation(answer)
        job = self.pending_job(self.store, key, "Private", "sonarr-cloud")
        with patch.object(self.bridge, "request", return_value=answer) as add:
            self.bridge.file_torrent(self.store, job, torrent, "magnet:?xt=fixture")
        add.assert_called_once()
        self.assertEqual(self.store.get(key)["state"], "stoppedUP")

    def test_one_missing_member_in_thirteen_does_not_change_completion(self):
        self.read.side_effect = ["sampled"] * 12 + ["unavailable"]
        self.file(count=13)
        self.checks.queue.join()
        self.assertEqual(
            [c.args[0]["file_index"] for c in self.read.call_args_list],
            list(range(1, 14)),
        )
        self.assertEqual(
            self.bridge.log.call_args_list,
            [
                call("Torrent filed (13 files)"),
                call("Torrent mounted observation: inconclusive_unavailable"),
            ],
        )
        row = self.store.get(HASH)
        self.assertEqual(
            (row["state"], row["progress"], len(row["files"])), ("stoppedUP", 1, 13)
        )
        self.assertEqual(json.loads(self.journal.read_text()), {HASH: row})
        self.assertEqual(self.bridge.Store(self.journal).get(HASH), row)
        self.assertEqual(self.read.call_count, 13)

    def test_unavailable_observer_never_changes_completed_job(self):
        self.store.readiness = None
        self.file()
        self.read.assert_not_called()
        self.bridge.log.assert_any_call(
            "Torrent mounted observation: inconclusive_unavailable"
        )

    def test_alias_uses_original_mapping_and_invalid_mapping_never_runs(self):
        torrent = encode(
            {
                b"info": {
                    b"name": b"Fixture.S01E01E02.mkv",
                    b"private": 1,
                    b"length": 32768,
                }
            }
        )
        key = self.bridge.torrent_identity(torrent)[0]
        self.file(key, torrent=torrent)
        self.checks.queue.join()
        self.assertIn("E01E02_", self.store.get(key)["files"][0]["name"])
        self.read.assert_called_once_with(
            {
                "hash": key,
                "file_index": 1,
                "size": 32768,
                "fuse_path": pack()["files"][0]["fuse_path"].replace(HASH[:8], key[:8]),
            }
        )
        self.file(mutation=lambda answer: answer.update(hash="f" * 40))
        self.checks.queue.join()
        self.assertEqual(self.read.call_count, 1)
        self.bridge.log.assert_any_call(
            "Torrent mounted observation: inconclusive_identity"
        )

    def test_regrab_during_read_discards_old_result_and_remaining_files(self):
        started, release = threading.Event(), threading.Event()

        def blocked(target):
            started.set()
            release.wait(5)
            return "sampled"

        self.read.side_effect = blocked
        try:
            self.file(count=3)
            self.assertTrue(started.wait(2))
            self.assertFalse(self.store.lock.locked())
            self.store.remove(HASH)
            self.pending_job(self.store, HASH, "Private", "sonarr-cloud")
        finally:
            release.set()
        self.checks.queue.join()
        self.read.assert_called_once()
        self.bridge.log.assert_called_once_with("Torrent filed (3 files)")
        self.assertEqual(self.details()["first_discarded"], 1)
        self.assertEqual(self.activity()["first_sampled"], 0)
        self.assertEqual(self.store.get(HASH)["state"], "metaDL")

    def test_replaced_completed_row_with_identical_fields_discards_final_result(self):
        def regrab(target):
            with self.store.lock:
                self.store.persist(HASH, dict(self.store.torrents[HASH]))
            return "sampled"

        self.read.side_effect = regrab
        self.file()
        self.checks.queue.join()
        self.read.assert_called_once()
        self.bridge.log.assert_called_once_with("Torrent filed (1 files)")
        self.assertEqual(self.details()["first_discarded"], 1)

    def test_other_job_can_finish_while_pack_waits(self):
        started, release, other = (
            threading.Event(),
            threading.Event(),
            threading.Event(),
        )

        def blocked(target):
            if target["hash"] == HASH:
                started.set()
                release.wait(5)
                return "timeout"
            other.set()
            return "sampled"

        self.read.side_effect = blocked
        try:
            self.file(count=3)
            self.assertTrue(started.wait(2))
            self.file("b" * 40)
            self.assertTrue(other.wait(2))
        finally:
            release.set()
        self.checks.queue.join()
        self.assertEqual(self.read.call_count, 2)
        self.bridge.log.assert_any_call("Torrent mounted observation: sampled")
        self.bridge.log.assert_any_call(
            "Torrent mounted observation: inconclusive_timeout"
        )

    def test_two_workers_round_robin_eight_jobs_and_skip_cancelled(self):
        keys = [f"{i:040x}" for i in range(9)]
        started = [threading.Event(), threading.Event()]
        resume, finish = threading.Event(), threading.Event()
        progress = threading.Event()
        order = []

        def check(target):
            key = target["hash"]
            order.append(key)
            if key == keys[1]:
                started[1].set()
                finish.wait(8)
                return "busy"
            if key == keys[0] and target["file_index"] == 1:
                started[0].set()
                resume.wait(8)
            if key == keys[0] and target["file_index"] == 2:
                progress.set()
            return "sampled"

        self.read.side_effect = check
        try:
            self.file(keys[0], count=2)
            self.assertTrue(started[0].wait(2))
            self.file(keys[1])
            self.assertTrue(started[1].wait(2))
            for key in keys[2:]:
                self.file(key)
            self.assertEqual(order, keys[:2])
            self.bridge.log.assert_any_call(
                "Torrent mounted observation: inconclusive_busy"
            )
            self.assertEqual(self.activity()["refused"], 1)
            self.store.remove(keys[2])
            resume.set()
            self.assertTrue(progress.wait(2))
            self.assertEqual(order, keys[:2] + keys[3:8] + [keys[0]])
        finally:
            resume.set()
            finish.set()
        self.checks.queue.join()
        self.assertEqual(
            self.bridge.log.call_args_list.count(
                call("Torrent mounted observation: inconclusive_busy")
            ),
            2,
        )

        self.assertEqual(self.details()["first_discarded"], 1)
        self.assertEqual(self.activity()["first_attempts"], 7)

    def activity(self):
        with self.store.lock:
            return self.checks.snapshot_locked()

    def details(self):
        with self.store.lock:
            return self.checks.details.copy()

    def test_unavailable_details_stay_per_pass_and_out_of_journal_and_logs(self):
        self.read.side_effect = [
            "sampled",
            "missing_header",
            "playback_guard",
            "helper_failure",
            "unavailable",
        ]
        self.file(count=2)
        self.checks.queue.join()
        saved = self.journal.read_bytes()
        self.advance(60)
        self.assertEqual(saved, self.journal.read_bytes())
        self.file("b" * 40)
        self.checks.queue.join()
        self.advance(60)
        self.assertEqual(self.activity()["first_unavailable"], 2)
        self.assertEqual(self.activity()["followup_unavailable"], 2)
        self.assertEqual(
            self.details(),
            {
                "first_playback_guard": 0,
                "followup_playback_guard": 1,
                "first_missing_header": 1,
                "followup_missing_header": 0,
                "first_helper_failure": 1,
                "followup_helper_failure": 0,
                "first_discarded": 0,
                "followup_discarded": 0,
            },
        )
        self.assertNotIn(HASH, str(self.bridge.log.call_args_list))
        for value in ("missing_header", "playback_guard", "helper_failure"):
            self.assertNotIn(value, str(self.bridge.log.call_args_list))
            self.assertNotIn(value, self.journal.read_text())

    def advance(self, seconds):
        self.now += seconds
        self.checks.tick()
        self.checks.queue.join()

    def test_followup_rechecks_whole_pack_after_delay_without_republishing(self):
        self.read.side_effect = ["sampled", "unavailable", "sampled", "sampled"]
        self.file(count=2)
        self.checks.queue.join()
        saved = self.journal.read_bytes()
        first = self.activity()
        self.assertEqual(first["first_attempts"], 1)
        self.assertEqual(first["first_unavailable"], 1)
        self.assertEqual((first["pending"], first["delayed"]), (1, 1))
        with (
            patch.object(self.store, "complete", side_effect=AssertionError) as publish,
            patch.object(self.bridge, "request", side_effect=AssertionError) as add,
        ):
            self.advance(59)
            self.assertEqual(self.read.call_count, 2)
            self.advance(1)
            self.advance(600)
            publish.assert_not_called()
            add.assert_not_called()
        self.assertEqual(
            [c.args[0]["file_index"] for c in self.read.call_args_list], [1, 2, 1, 2]
        )
        after = self.activity()
        self.assertEqual(after["followup_attempts"], 1)
        self.assertEqual(after["followup_sampled"], 1)
        self.assertEqual((after["pending"], after["delayed"]), (0, 0))
        self.assertEqual(self.journal.read_bytes(), saved)
        self.bridge.log.assert_any_call("Torrent mounted follow-up: sampled")
        self.assertNotIn(HASH, str(self.bridge.log.call_args_list))

    def test_duplicate_raw_mapping_keys_skip_samples_but_keep_staging(self):
        b = self.bridge
        self.read.return_value = "timeout"
        for i, (field, duplicate) in enumerate(
            (
                ('"files":', '"files": [], "files":'),
                ('"file_index":', '"file_index": 91, "file_index":'),
            )
        ):
            with self.subTest(field=field):
                key = f"{i:040x}"
                answer = pack()
                answer["hash"] = key
                raw = (
                    json.dumps(answer)
                    .replace(HASH[:8], key[:8])
                    .replace(field, duplicate)
                    .encode()
                )
                job = self.pending_job(self.store, key, "Private", "sonarr-cloud")
                with patch.object(b.HTTP, "open", return_value=Response(raw)) as add:
                    b.file_torrent(self.store, job, None, "magnet:?xt=fixture")
                add.assert_called_once()
                self.checks.queue.join()
                row = self.store.get(key)
                self.assertEqual(row["state"], "stoppedUP")
                self.assertEqual(len(row["files"]), 1)
                self.assertEqual(row["progress"], 1)
                self.assertEqual(self.activity()["pending"], 0)
                self.read.assert_not_called()
        self.advance(60)
        self.read.assert_not_called()

    def test_worker_dispatches_due_followup_without_another_submission(self):
        started = threading.Event()

        def sample(_target):
            if self.read.call_count == 1:
                return "timeout"
            started.set()
            return "mismatch"

        self.read.side_effect = sample
        with patch.object(self.bridge, "MOUNTED_DELAY", 0):
            self.file()
            self.assertTrue(started.wait(2))
            self.checks.queue.join()
        got = self.activity()
        self.assertEqual(got["followup_mismatch"], 1)
        self.assertEqual(got["pending"], 0)
        self.assertEqual(self.read.call_count, 2)

    def test_cancel_waiting_job_releases_slot_only_after_successful_removal(self):
        self.read.return_value = "unavailable"
        self.file()
        self.checks.queue.join()
        with (
            patch.object(self.store, "save", side_effect=OSError("private")),
            self.assertRaises(OSError),
        ):
            self.store.remove(HASH)
        self.assertEqual(self.activity()["delayed"], 1)
        self.assertEqual(self.details()["followup_discarded"], 0)
        self.store.remove(HASH)
        self.assertEqual(self.details()["followup_discarded"], 1)
        self.assertEqual(self.activity()["pending"], 0)
        self.advance(60)
        self.read.assert_called_once()

    def test_untrusted_outcome_never_creates_a_counter_or_appears_in_logs(self):
        self.read.side_effect = ["private-unknown", OSError("private-unknown")]
        with self.store.lock:
            self.checks.counts["first_attempts"] = 2**53 - 1
        self.file()
        self.checks.queue.join()
        self.advance(60)
        got = self.activity()
        self.assertEqual(got["first_attempts"], 2**53 - 1)
        self.assertEqual(got["first_unavailable"], 1)
        self.assertEqual(got["followup_unavailable"], 1)
        self.assertNotIn("private-unknown", str(got))
        self.assertNotIn("private-unknown", str(self.bridge.log.call_args_list))

    def test_only_one_followup_for_transient_results(self):
        self.read.side_effect = [
            "busy",
            "timeout",
            "mismatch",
            "sampled",
            "busy",
            "timeout",
        ]
        for i in range(4):
            self.file(f"{i:040x}")
            self.checks.queue.join()
        self.file(
            "f" * 40,
            count=2,
            mutation=lambda answer: answer["files"][1].update(file_index=1),
        )
        self.checks.queue.join()
        self.assertEqual(self.activity()["delayed"], 2)
        self.advance(60)
        self.advance(600)
        got = self.activity()
        for name in (
            "first_busy",
            "first_timeout",
            "first_mismatch",
            "first_sampled",
            "followup_busy",
            "followup_timeout",
        ):
            self.assertEqual(got[name], 1, name)
        self.assertEqual((got["first_attempts"], got["followup_attempts"]), (4, 2))
        self.assertEqual(got["pending"], 0)
        self.assertEqual(self.read.call_count, 6)

    def test_cold_burst_reserves_room_for_immediate_observations(self):
        self.read.return_value = "timeout"
        for i in range(9):
            self.file(f"{i:040x}")
            self.checks.queue.join()
        got = self.activity()
        self.assertEqual(got["first_attempts"], 9)
        self.assertEqual(got["pending"], 4)
        self.assertEqual(got["followup_skipped"], 5)
        self.assertEqual(got["refused"], 0)
        self.read.return_value = "sampled"
        self.advance(60)
        self.assertEqual(self.activity()["followup_sampled"], 4)
        self.assertEqual(self.activity()["pending"], 0)

    def test_replaced_delayed_and_inflight_followups_do_not_report(self):
        self.read.return_value = "busy"
        self.file()
        self.checks.queue.join()
        with self.store.lock:
            self.store.persist(HASH, dict(self.store.torrents[HASH]))
        self.assertEqual(self.activity()["pending"], 0)
        self.advance(60)
        self.read.assert_called_once()
        self.store.remove(HASH)
        self.file(count=2)
        self.checks.queue.join()

        def regrab(_target):
            self.store.remove(HASH)
            self.pending_job(self.store, HASH, "Private", "sonarr-cloud")
            return "missing_header"

        self.read.side_effect = regrab
        self.advance(60)
        got = self.activity()
        self.assertEqual(got["followup_attempts"], 1)
        self.assertEqual(got["followup_sampled"], 0)
        self.assertEqual(got["followup_unavailable"], 0)
        self.assertEqual(self.details()["followup_discarded"], 2)
        self.assertEqual(self.details()["followup_missing_header"], 0)
        self.assertEqual(got["pending"], 0)
        self.assertEqual(self.read.call_count, 3)
        self.assertNotIn("follow-up", str(self.bridge.log.call_args_list))

    def test_close_cancels_waiting_and_drops_inflight_outcome(self):
        self.read.return_value = "unavailable"
        self.file()
        self.checks.queue.join()
        entered, release = threading.Event(), threading.Event()

        def block(_target):
            entered.set()
            release.wait(5)
            return "sampled"

        self.read.side_effect = block
        try:
            self.file("b" * 40)
            self.assertTrue(entered.wait(2))
            self.checks.__exit__()
        finally:
            release.set()
        self.advance(60)
        self.assertEqual(self.read.call_count, 2)
        self.assertIsNone(self.activity())
        self.assertFalse(self.checks.delayed)
        self.assertEqual(self.checks.pending, 0)
        self.assertEqual(self.checks.counts["first_sampled"], 0)
        self.assertNotIn("observation: sampled", str(self.bridge.log.call_args_list))
