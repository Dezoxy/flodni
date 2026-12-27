"""A torrent is importable only after one fresh complete mounted pass."""

import io
import json
import os
import threading
import time
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import call, patch

from test_bridge import LocalBridgeTest, synthetic_torrent
from test_readiness_checks import HASH, pack
from test_torrent_alias import encode


class ReadinessEnforcementChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        b = self.bridge
        b.TORRENT_READINESS = "enforce"
        b.LINK_ROOT.mkdir()
        self.journal = self.root / "torrents.json"
        self.now = 1800000000
        self.clock = self.enterContext(patch.object(b, "time", wraps=time))
        self.clock.time.side_effect = lambda: self.now
        self.clock.monotonic.side_effect = lambda: self.now
        self.enterContext(
            patch.object(b, "library_request", return_value={"type": "tv", "season": 1})
        )
        self.request = b.request
        self.add = self.enterContext(patch.object(b, "request"))
        self.sample = self.enterContext(
            patch.object(b, "mounted_header", return_value="sampled")
        )
        self.restart()

    def restart(self):
        self.store = self.bridge.Store(self.journal)
        self.handler = SimpleNamespace(
            store=self.store,
            reply=lambda body, status=200, **kw: (
                body if status == 200 else (status, body)
            ),
        )

    def pending(self, key=HASH):
        return self.pending_job(self.store, key, "Fixture", "sonarr-cloud")

    def file(self, count=1, key=HASH, *, torrent=None):
        answer = pack(count)
        answer["hash"] = key
        for f in answer["files"]:
            f["fuse_path"] = f["fuse_path"].replace(HASH[:8], key[:8])
            f["path"] = "/private/stub"
        self.add.return_value = answer
        self.bridge.file_torrent(
            self.store, self.pending(key), torrent, "magnet:?xt=fixture"
        )

    def run_pass(self):
        gate = self.store.gate
        with gate.checks:
            gate.tick()
            gate.checks.queue.join()

    def api(self, route, **fields):
        return self.bridge.Bridge.api(self.handler, "torrents/" + route, fields, [])

    def hidden(self, key=HASH, state="checkingDL", size=None):
        (info,) = self.api("info", hashes=key)
        self.assertEqual(
            (info["state"], info["progress"], info["completion_on"]), (state, 0, -1)
        )
        self.assertEqual((info["content_path"], info["save_path"]), ("", ""))
        self.assertEqual(self.api("properties", hash=key)["save_path"], "")
        self.assertEqual(self.api("files", hash=key), [])
        if size is not None:
            self.assertEqual((info["size"], info["total_size"]), (size, size))
            self.assertEqual(self.api("properties", hash=key)["total_size"], size)
        row = self.store.get(key)
        self.assertFalse({"files", "content_path", "completion_on"} & row.keys())
        return row

    def test_unavailable_reasons_do_not_change_enforcement_or_persist(self):
        for result in (
            "unavailable",
            "playback_guard",
            "missing_header",
            "helper_failure",
        ):
            with self.subTest(result=result):
                self.restart()
                self.sample.return_value = result
                self.file()
                self.run_pass()
                plan = self.hidden()["readiness"]
                self.assertEqual((plan["attempt"], plan["due"]), (1, self.now + 15))
                self.assertNotIn(result, self.journal.read_text())
                self.assertNotIn(result, str(self.bridge.log.call_args_list))
                self.assertIsNone(self.store.readiness)
                self.store.remove(HASH)

    def test_bad_thirteenth_header_and_restart_resample_every_member(self):
        self.hidden_after_add = False

        def add(*_args, **_kwargs):
            self.hidden_after_add = self.hidden(size=0)["state"] == "checkingDL"
            return pack(13)

        self.add.side_effect = add
        self.file(13)
        self.assertTrue(self.hidden_after_add)
        self.hidden(size=13 * 32768)
        self.assertFalse(list(self.bridge.LINK_ROOT.iterdir()))
        order = []

        def check(target):
            row = json.loads(self.journal.read_text())[HASH]
            order.append((row["readiness"]["attempt"], target["file_index"]))
            return "unavailable" if len(order) == 13 else "sampled"

        self.sample.side_effect = check
        self.run_pass()
        row = self.hidden(size=13 * 32768)
        self.assertNotIn("/private", self.journal.read_text())
        self.assertFalse(list(self.bridge.LINK_ROOT.iterdir()))
        self.assertNotIn(
            call("Torrent readiness verified"), self.bridge.log.call_args_list
        )
        self.restart()
        self.run_pass()
        self.assertEqual(len(order), 13)
        self.now = row["readiness"]["due"]
        self.restart()
        self.run_pass()
        self.assertEqual(order, [(n, i) for n in (1, 2) for i in range(1, 14)])
        self.add.assert_called_once()
        (info,) = self.api("info")
        self.assertEqual(
            (info["state"], info["progress"], info["completion_on"]),
            ("stoppedUP", 1, self.now),
        )
        self.assertEqual(len(self.api("files", hash=HASH)), 13)
        self.assertEqual(len(list(Path(info["content_path"]).iterdir())), 13)
        self.assertNotIn("readiness", self.store.get(HASH))
        self.bridge.log.assert_any_call("Torrent readiness verified")

    def test_combined_episode_restarts_with_one_original_target_and_alias(self):
        data = encode(
            {
                b"info": {
                    b"name": b"Fixture.S01E01E02.mkv",
                    b"private": 1,
                    b"length": 32768,
                }
            }
        )
        key = self.bridge.torrent_identity(data)[0]
        self.file(key=key, torrent=data)
        self.hidden(key)
        self.restart()
        self.run_pass()
        self.sample.assert_called_once()
        target = self.sample.call_args.args[0]["fuse_path"]
        self.assertNotIn("E01E02", target)
        (file,) = self.api("files", hash=key)
        self.assertIn("E01E02", file["name"])
        link = Path(self.store.get(key)["content_path"]) / file["name"]
        self.assertEqual(os.readlink(link), "/cloud/virtual/" + target)

    def test_invalid_saved_selection_or_alias_is_held_without_any_read(self):
        self.file()
        original = self.journal.read_text()
        for edit in (
            lambda p: p.update(hash="f" * 40),
            lambda p: p.update(attempt=-1),
            lambda p: p.update(attempt=10),
            lambda p: p.update(attempt=9, started=self.now, due=self.now),
            lambda p: p["files"][0].update(size=1),
            lambda p: p.update(expires=self.now + 3600),
            lambda p: p.update(season=2),
            lambda p: p.update(season=[]),
            lambda p: p.update(aliases=[]),
            lambda p: p.update(aliases={Path(p["files"][0]["fuse_path"]).name: []}),
            lambda p: p.update(files=[None]),
            lambda p: p.update(files={}),
            lambda p: p.update(
                aliases={Path(p["files"][0]["fuse_path"]).name: "../outside"}
            ),
            lambda p: p["files"][0].update(fuse_path="/private"),
            lambda p: p["files"][0].update(file_index=False),
            lambda p: p["files"][0].update(unexpected="private"),
        ):
            rows = json.loads(original)
            edit(rows[HASH]["readiness"])
            self.journal.write_text(json.dumps(rows))
            self.restart()
            self.hidden(state="stoppedDL")
        self.sample.assert_not_called()
        self.assertFalse(list(self.bridge.LINK_ROOT.iterdir()))

    def test_strict_add_refuses_duplicate_files_before_sampling(self):
        body = (
            json.dumps(pack(13))[:-1] + ', "files":' + json.dumps(pack()["files"]) + "}"
        )
        self.add.side_effect = self.request
        with patch.object(
            self.bridge.HTTP,
            "open",
            side_effect=lambda *a, **k: io.BytesIO(body.encode()),
        ):
            self.file()
            self.run_pass()
            self.hidden(state="stoppedDL")
            self.sample.assert_not_called()
            self.assertEqual(self.request(self.bridge.FLODNI_URL), pack())

    def test_enforcement_requires_usable_roots_before_opening_state(self):
        for key in ("LINK_ROOT", "CLOUD_ROOT"):
            for value in (
                "",
                "relative",
                "/",
                "///",
                "/dir/../media",
                "/path/./here",
                "/dir/.",
            ):
                with (
                    self.subTest(key=key, value=value),
                    patch.dict(
                        os.environ, {key: value, "BRIDGE_TORRENT_READINESS": "enforce"}
                    ),
                ):
                    b = self.load_bridge()
                    with (
                        patch.object(b, "bridge_port", side_effect=ValueError),
                        self.assertRaisesRegex(
                            SystemExit, "Invalid torrent readiness roots"
                        ),
                    ):
                        b.main([])
        for mode, value in (
            ("enforce", "/media/fixture///"),
            ("mounted", "relative"),
            ("0", ""),
        ):
            with patch.dict(
                os.environ,
                {
                    "LINK_ROOT": value,
                    "CLOUD_ROOT": value,
                    "BRIDGE_TORRENT_READINESS": mode,
                },
            ):
                b = self.load_bridge()
                with (
                    patch.object(b, "bridge_port", side_effect=ValueError),
                    self.assertRaisesRegex(SystemExit, "Bridge listener unavailable"),
                ):
                    b.main([])

    def test_expiry_or_shutdown_during_journal_write_prevents_publication(self):
        original_dump = json.dump
        for delay in (120, 1801, None):
            with self.subTest(delay=delay):
                self.restart()
                self.file()

                def delayed(rows, *args, delay=delay, **kwargs):
                    original_dump(rows, *args, **kwargs)
                    if rows[HASH]["state"] == "stoppedUP":
                        if delay is None:
                            self.store.gate.stopping.set()
                        else:
                            self.now += delay

                with patch.object(json, "dump", side_effect=delayed):
                    self.run_pass()
                self.hidden(size=32768)
                self.assertEqual(
                    json.loads(self.journal.read_text())[HASH]["state"], "checkingDL"
                )
                self.assertFalse(list(self.bridge.LINK_ROOT.rglob("*.mkv")))
                self.assertNotIn(
                    call("Torrent readiness verified"), self.bridge.log.call_args_list
                )
                self.store.remove(HASH)

    def test_success_is_logged_only_after_publication_outside_lock(self):
        observations = []

        def capture(message):
            if message == "Torrent readiness verified":
                observations.append(
                    (
                        self.store.lock.locked(),
                        json.loads(self.journal.read_text())[HASH]["state"],
                    )
                )

        self.bridge.log.side_effect = capture
        self.file()
        self.run_pass()
        self.assertEqual(observations, [(False, "stoppedUP")])

    def test_incomplete_add_and_mapping_held_survive_rollback(self):
        self.pending()
        self.restart()
        self.hidden(state="stoppedDL")
        self.store.remove(HASH)
        self.add.side_effect = TimeoutError("private")
        self.file()
        self.hidden(state="stoppedDL")
        self.store.remove(HASH)
        self.add.side_effect = lambda *_a, **_k: pack() | {"hash": "f" * 40}
        self.file()
        self.hidden(state="stoppedDL")
        self.store.remove(HASH)
        self.add.side_effect = None
        self.file()
        with patch.object(self.bridge, "TORRENT_READINESS", "0"):
            self.restart()
            self.hidden(state="stoppedDL")
            self.pending("b" * 40)
        self.restart()
        self.hidden(state="stoppedDL")
        self.assertEqual(self.store.get("b" * 40)["state"], "error")
        self.sample.assert_not_called()
        self.assertNotIn("private", self.journal.read_text())

    def test_explicit_configured_low_seeder_rejection_is_unchanged(self):
        data, key = synthetic_torrent(b"7:privatei0e")
        with (
            patch.object(self.bridge, "PUBLIC_TRACKERS", ("fixture",)),
            patch.object(self.bridge, "public_seeders", return_value=1),
        ):
            self.file(key=key, torrent=data)
        self.assertEqual(self.store.get(key)["state"], "error")
        self.add.assert_not_called()
        self.sample.assert_not_called()

    def test_enforced_movie_resumes_on_server_start_and_workers_stop(self):
        b = self.bridge
        job = self.pending_job(self.store, HASH, "Fixture", "radarr-cloud")
        answer = {
            "hash": HASH,
            "type": "movie",
            "files": [
                {
                    "file_index": 1,
                    "size": 4096,
                    "fuse_path": f"movies/Fixture_1080p_{HASH[-8:]}.mkv",
                }
            ],
        }
        self.add.return_value = answer
        b.library_request.return_value = {"type": "movie"}
        b.file_torrent(self.store, job, None, "magnet:?xt=fixture")
        self.hidden(size=4096)
        (self.root / "cloud-bridge-password").write_text("synthetic")
        sampled = threading.Event()

        def sample(_target):
            sampled.set()
            return "sampled"

        def serve():
            self.assertTrue(sampled.wait(2))
            b.Bridge.store.gate.checks.queue.join()

        self.sample.side_effect = sample
        with patch.object(b, "BridgeServer") as server:
            server.return_value.serve_forever.side_effect = serve
            try:
                b.main([])
            finally:
                if server.return_value.serve_forever.called:
                    os.close(b.Bridge.counts.directory)
        gate = b.Bridge.store.gate
        self.assertFalse(any(t.is_alive() for t in [gate.thread, *gate.checks.workers]))
        self.assertEqual(b.Bridge.store.get(HASH)["state"], "stoppedUP")
        self.add.assert_called_once()

    def test_stuck_request_expires_while_healthy_job_progresses(self):
        started, release, done = threading.Event(), threading.Event(), threading.Event()

        def blocked(target):
            if target["hash"] == HASH:
                started.set()
                release.wait(5)
            return "sampled"

        self.sample.side_effect = blocked
        self.file()
        gate = self.store.gate
        finish = gate.checks.on_done

        def finished(job):
            finish(job)
            if job["hash"] != HASH:
                done.set()

        gate.checks.on_done = finished
        with gate.checks:
            try:
                gate.tick()
                self.assertTrue(started.wait(2))
                self.assertFalse(self.store.lock.locked())
                self.file(key="b" * 40)
                gate.tick()
                self.assertTrue(done.wait(2))
                self.assertEqual(self.store.get("b" * 40)["state"], "stoppedUP")
                self.now += 1800
                gate.tick()
                self.hidden(state="stoppedDL")
            finally:
                release.set()
            gate.checks.queue.join()
        self.hidden(state="stoppedDL")

    def test_no_late_promotion_after_pass_timeout_or_regrab(self):
        def slow(_target):
            self.now += 121
            return "sampled"

        self.sample.side_effect = slow
        self.file(count=2)
        self.run_pass()
        self.sample.assert_called_once()
        self.hidden()
        self.restart()

        def replace(_target):
            self.store.remove(HASH)
            self.pending()
            return "sampled"

        self.sample.side_effect = replace
        self.run_pass()
        self.assertNotIn("readiness", self.hidden())
        self.assertFalse(list(self.bridge.LINK_ROOT.iterdir()))

    def test_bounded_retries_end_in_visible_manual_hold(self):
        self.sample.return_value = "busy"
        self.file()
        start = self.now
        for _ in range(12):
            self.restart()
            self.run_pass()
            row = self.store.get(HASH)
            if row["state"] == "stoppedDL":
                break
            self.assertGreater(row["readiness"]["due"], self.now)
            self.now = row["readiness"]["due"]
        self.assertEqual(self.now - start, 1800)
        self.assertEqual(self.sample.call_count, 9)
        held = self.hidden(state="stoppedDL", size=32768)
        self.assertTrue(self.store.claim([(HASH, "Retry", None, None)], "sonarr-cloud"))
        self.assertEqual(self.store.get(HASH), held)
        self.add.assert_called_once()
        group = self.bridge.dashboard_group(held, True, None)
        self.assertEqual(
            group, ("sonarr", "torrent", "on_hold", "readiness", "unknown")
        )
        row = self.bridge.dashboard_job(held, group, None, ())
        self.assertEqual(row["stage"], "unknown")
        self.assertIs(row["readiness_hold"], True)
        with self.bridge.open_directory(self.root) as state:
            self.assertFalse(
                any(
                    self.bridge.audit_references(
                        state, "torrents.json", self.bridge.CATEGORIES
                    ).values()
                )
            )

    def test_readiness_cap_rejects_new_grabs_without_occupying_filing_slots(self):
        for i in range(8):
            self.file(key=f"{i:040x}")
        self.assertEqual(self.store.workers, 0)
        before = self.journal.read_bytes()
        reply = self.bridge.Bridge.add(
            self.handler,
            {"category": "sonarr-cloud", "urls": "magnet:?xt=urn:btih:" + HASH},
            [],
        )
        self.assertEqual(reply, (503, "busy"))
        self.assertEqual(self.journal.read_bytes(), before)
        self.sample.assert_not_called()

    def test_failed_attempt_or_publication_write_never_publishes(self):
        self.file()
        with patch.object(self.store, "save", side_effect=OSError("private")):
            self.run_pass()
        self.sample.assert_not_called()
        self.restart()
        save = self.store.save

        def fail_final(rows=None, **kwargs):
            if rows and rows[HASH]["state"] == "stoppedUP":
                raise OSError("private")
            save(rows, **kwargs)

        with patch.object(self.store, "save", side_effect=fail_final):
            self.run_pass()
        self.sample.assert_called_once()
        self.assertFalse(list(self.bridge.LINK_ROOT.rglob("*.mkv")))
        self.assertNotIn(
            call("Torrent readiness verified"), self.bridge.log.call_args_list
        )
        self.assertNotIn("private", self.journal.read_text())
        self.assertNotEqual(
            json.loads(self.journal.read_text())[HASH]["state"], "stoppedUP"
        )
