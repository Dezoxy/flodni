"""Recoveries observe only saved attempts and local catalog and link evidence."""

import io
import json
import os
import stat
import threading
from contextlib import redirect_stdout
from http.server import BaseHTTPRequestHandler
from unittest.mock import patch

from test_bridge import LocalBridgeTest

UID = "b" * 64
HASH = "a" * 40
ANSWER = {
    "id": UID,
    "files": [
        {"path": f"usenet/{UID}/first.mkv", "size": 20},
        {"path": f"usenet/{UID}/second.mp4", "size": 10},
    ],
}
TORRENT = {
    "hash": HASH,
    "fuse_path": "movies/Private/Private.mkv",
    "size": 42,
    "file_index": 1,
}


class InterruptedChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        b = self.b = self.bridge
        b.STATE_DIR = self.root.resolve()
        b.LINK_ROOT = b.STATE_DIR / "links"
        b.LINK_ROOT_RAW = str(b.LINK_ROOT)
        for category in ("sonarr-usenet", "radarr-cloud"):
            (b.LINK_ROOT / category).mkdir(parents=True)
        self.store = b.Store(b.STATE_DIR / "torrents.json")
        self.news = b.Usenet("synthetic")
        self.companion = self.root / "usenet-manifests.json"
        self.calls = []
        self.reply = (200, ANSWER)
        b.FLODNI_TOKEN_FILE.write_text("local-only")
        fixture = self

        class Core(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_GET(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                fixture.calls.append(
                    (self.command, self.path, self.headers.get("Authorization"), body)
                )
                code, answer = fixture.reply
                raw = (
                    answer if isinstance(answer, bytes) else json.dumps(answer).encode()
                )
                self.send_response(code)
                self.send_header("Content-Length", str(len(raw)))
                if code == 302:
                    self.send_header("Location", "/elsewhere")
                self.end_headers()
                self.wfile.write(raw)

            do_POST = do_GET

        b.FLODNI_URL = self.serve(Core)

    def queue(self, data=b"private upload"):
        with patch.object(threading.Thread, "start"):
            self.uid = self.news.add("sonarr-usenet", "Private.nzb", data)
        self.folder = self.b.job_folder(self.news.jobs[self.uid])
        return self.uid

    def interrupt(self, boundary="after"):
        b = self.b
        self.queue()
        stage = b.job_links

        def stop(job, paths):
            if boundary != "before":
                stage(job, paths[:1] if boundary == "partial" else paths)
            raise SystemExit

        with (
            patch.object(b, "submit_nzb", return_value=ANSWER),
            patch.object(b, "job_links", side_effect=stop),
            self.assertRaises(SystemExit),
        ):
            self.news.file(self.uid, b"private upload")
        self.news = b.Usenet("synthetic")

    def torrent(self):
        b = self.b
        job = self.pending_job(self.store, HASH, "Private", "radarr-cloud")
        self.store = b.Store(self.store.path)
        self.reply = (200, [TORRENT])
        return job

    def check(self, core, staging, *, torrent=False, category="sonarr-usenet"):
        result = self.b.interrupted_report()
        self.assertEqual(
            result,
            {
                "status": "ok",
                "groups": [
                    {
                        "category": "radarr-cloud" if torrent else category,
                        "action": "review" if torrent else "hold",
                        "core": core,
                        "staging": staging,
                        "count": 1,
                    }
                ],
            },
        )
        return result

    def test_press_restart_before_receipt_does_not_infer_manifest(self):
        self.queue()
        self.news = self.b.Usenet("synthetic")
        self.check("unknown", "unknown")
        self.assertFalse(self.calls)
        self.assertFalse(self.companion.exists())

    def test_restart_after_receipt_before_links(self):
        self.interrupt("before")
        self.check("matched", "absent")
        self.assertFalse(self.folder.exists())

    def test_partial_links_are_preserved(self):
        self.interrupt("partial")
        self.check("matched", "conflict")
        self.assertTrue((self.folder / "first.mkv").is_symlink())

    def test_complete_links_stay_on_hold_until_intentional_removal(self):
        b = self.b
        self.interrupt()
        link = self.folder / "first.mkv"
        self.assertEqual(stat.S_IMODE(self.companion.stat().st_mode), 0o600)
        raw = self.companion.read_bytes()
        self.assertNotIn(b"private upload", raw)
        self.assertNotIn(b"Private", raw)
        self.assertNotIn(str(b.CLOUD_ROOT).encode(), raw)
        for _ in range(2):
            self.news = b.Usenet("synthetic")
            self.assertTrue(link.is_symlink())
            self.check("matched", "matched")
            self.assertEqual(self.news.jobs[self.uid]["status"], "Paused")
            self.assertEqual(
                self.news.add("sonarr-usenet", "Private.nzb", b"private upload"),
                self.uid,
            )
            method, path, auth, body = self.calls[-1]
            self.assertEqual(
                (method, path, auth),
                ("POST", "/api/library/nzb/lookup", "Bearer local-only"),
            )
            self.assertEqual(json.loads(body), {"id": UID})
            self.assertEqual(self.companion.read_bytes(), raw)
        self.news.remove({"value": self.uid})
        self.assertFalse(link.is_symlink())
        self.assertNotIn(self.uid, self.companion.read_text())
        self.assertFalse(b.interrupted_report()["groups"])

    def test_manifest_and_target_mismatch_or_unsafe_folder(self):
        self.interrupt()
        self.reply = (200, dict(ANSWER, files=[dict(ANSWER["files"][0], size=99)]))
        self.check("conflict", "matched")
        self.reply = (404, {"status": "absent"})
        self.check("absent", "matched")
        for code, reply in (
            (404, b"old version"),
            (403, b"private"),
            (302, {}),
            (200, b"["),
            (200, b"x" * 131073),
        ):
            self.reply = code, reply
            self.check("unknown", "matched")
        self.assertEqual(len(self.calls), 7)
        self.reply = 200, ANSWER
        extra = self.folder / "extra"
        extra.write_text("unrelated")
        self.check("matched", "conflict")
        extra.unlink()
        leaf = self.folder / "first.mkv"
        leaf.unlink()
        leaf.symlink_to("/different/first.mkv")
        self.check("matched", "conflict")
        outside = self.root / "outside"
        self.folder.rename(outside)
        self.folder.symlink_to(outside)
        self.check("matched", "conflict")
        self.assertTrue(self.folder.is_symlink())

    def test_no_lookup_or_overwrite_for_untrusted_evidence(self):
        self.interrupt()
        raw = self.companion.read_bytes()
        for bad in (
            raw.replace(b"first.mkv", b"other.mkv"),
            raw + b"{}",
            raw[:-1] + b',"version":1}',
            b"x" * (self.b.MANIFEST_BYTES + 1),
        ):
            self.companion.write_bytes(bad)
            self.check("unknown", "unknown")
        self.companion.write_bytes(raw)
        self.companion.chmod(0o644)
        self.check("unknown", "unknown")
        self.companion.chmod(0o600)
        other = self.root / "other"
        other.hardlink_to(self.companion)
        self.check("unknown", "unknown")
        self.companion.unlink()
        self.companion.symlink_to(other)
        self.check("unknown", "unknown")
        self.assertFalse(self.calls)
        self.queue(b"new")
        with patch.object(self.b, "submit_nzb", return_value=ANSWER):
            self.news.file(self.uid, b"new")
        self.assertEqual(self.news.jobs[self.uid]["status"], "Completed")
        self.assertTrue(self.folder.exists())
        self.assertTrue(self.companion.is_symlink())
        self.assertEqual(other.read_bytes(), raw)

    def test_attempt_must_match_journal(self):
        self.interrupt()
        for field, new in (
            ("digest", "f" * 64),
            ("name", "Other"),
            ("category", "radarr-usenet"),
        ):
            job = dict(self.news.jobs[self.uid], **{field: new})
            self.news.path.write_text(json.dumps({self.uid: job}))
            self.check("unknown", "unknown", category=job["category"])
        self.assertFalse(self.calls)

    def test_completed_manifest_and_failed_removal(self):
        self.queue()
        with patch.object(self.b, "submit_nzb", return_value=ANSWER):
            self.news.file(self.uid, b"private upload")
        raw = self.companion.read_bytes()
        row = json.loads(raw)["jobs"][self.uid]
        self.assertEqual(row["files"], {"first.mkv": 20, "second.mp4": 10})
        with (
            patch.object(self.news, "save", side_effect=OSError),
            self.assertRaises(OSError),
        ):
            self.news.remove({"value": self.uid})
        self.assertEqual(self.companion.read_bytes(), raw)
        self.news.remove({"value": self.uid})
        self.assertNotIn(self.uid, self.companion.read_text())

    def test_failed_manifest_saves_precede_staging(self):
        b = self.b
        sync = os.fsync
        for directory in (False, True):
            self.queue(str(directory).encode())
            failed = []

            def fail(fd, failed=failed, directory=directory):
                if not failed and stat.S_ISDIR(os.fstat(fd).st_mode) == directory:
                    failed.append(True)
                    raise OSError("private")
                sync(fd)

            with (
                patch.object(os, "fsync", fail),
                patch.object(b, "submit_nzb", return_value=ANSWER),
            ):
                self.news.file(self.uid, b"fixture")
            self.assertTrue(failed)
            self.assertEqual(self.news.jobs[self.uid]["status"], "Completed")
            self.assertTrue(self.folder.exists())
            self.assertFalse(self.news.paused)
            self.assertEqual(self.news.manifests_paused, directory)
        self.assertNotIn("private", str(b.log.mock_calls))
        self.assertIn("sync failed", str(b.log.mock_calls))
        raw = self.companion.read_bytes()
        self.queue(b"later")
        with patch.object(b, "submit_nzb", return_value=ANSWER):
            self.news.file(self.uid, b"later")
        self.assertEqual(self.news.jobs[self.uid]["status"], "Completed")
        self.assertEqual(self.companion.read_bytes(), raw)
        self.assertFalse(b.Usenet("synthetic").manifests_paused)

    def test_exact_hash_and_complete_unique_link_set_only(self):
        b = self.b
        job = self.torrent()
        self.assertNotIn("grab it again", self.store.get(HASH)["message"])
        path = TORRENT["fuse_path"]
        self.check("matched", "absent", torrent=True)
        self.assertEqual(self.calls[-1][:2], ("GET", "/api/library/list?type=movies"))
        with b.stage_torrent(job, [path]) as folder:
            self.check("matched", "matched", torrent=True)
            self.reply = 200, [dict(TORRENT, hash=HASH[:8] + "b" * 32)]
            self.check("absent", "unknown", torrent=True)
            self.reply = 200, [TORRENT, TORRENT]
            self.check("conflict", "unknown", torrent=True)
            self.reply = 403, b"private"
            self.check("unknown", "unknown", torrent=True)
            self.reply = 200, [TORRENT]
            with b.stage_torrent(job, [path]):
                self.check("matched", "conflict", torrent=True)
            self.assertTrue((folder / "Private.mkv").is_symlink())
        self.assertEqual(self.store.get(HASH)["state"], "error")

    def test_operator_filter_and_reobservation_are_screened_and_read_only(self):
        b = self.b
        self.interrupt()
        self.torrent()
        before = self.news.path.read_bytes()
        for result in ((503, b"secret"), (200, ANSWER)):
            self.reply = result
            out = io.StringIO()
            with (
                redirect_stdout(out),
                patch.object(b.sys, "stdin", io.StringIO(self.uid + "\n")),
            ):
                b.main(["--interrupted-report", "--job-stdin"])
            self.assertEqual(
                json.loads(out.getvalue())["groups"][0]["core"],
                "matched" if result[0] == 200 else "unknown",
            )
            for text in (
                self.uid,
                HASH,
                UID,
                "Private",
                "secret",
                "local-only",
                "first.mkv",
                str(self.root),
            ):
                self.assertNotIn(text, out.getvalue())
        self.assertEqual(len(self.calls), 2)
        self.assertEqual(self.news.path.read_bytes(), before)

    def test_interrupted_removal_keeps_unknown_and_changed_links(self):
        self.interrupt()
        changed = self.folder / "first.mkv"
        changed.unlink()
        changed.symlink_to(f"{self.b.CLOUD_ROOT}/usenet/{UID}/other.mkv")
        extra = self.folder / "extra.mkv"
        extra.symlink_to(f"{self.b.CLOUD_ROOT}/usenet/{UID}/second.mp4")
        self.news.remove({"value": self.uid})
        self.assertTrue(changed.is_symlink())
        self.assertTrue(extra.is_symlink())
        self.assertFalse((self.folder / "second.mp4").is_symlink())
        self.assertNotIn(self.uid, self.companion.read_text())

    def test_interrupted_removal_without_proof_keeps_links(self):
        self.interrupt()
        self.companion.write_text("{}")
        self.news.remove({"value": self.uid})
        self.assertTrue((self.folder / "first.mkv").is_symlink())
        self.assertEqual(self.companion.read_text(), "{}")

    def test_replaced_companion_before_publication_is_not_overwritten(self):
        b = self.b
        self.queue()
        sync = os.fsync

        def swap(fd):
            sync(fd)
            if not self.companion.exists():
                self.companion.write_text("unknown")

        with (
            patch.object(b, "submit_nzb", return_value=ANSWER),
            patch.object(os, "fsync", swap),
        ):
            self.news.file(self.uid, b"fixture")
        self.assertTrue(self.folder.exists())
        self.assertEqual(self.companion.read_text(), "unknown")
        self.assertEqual(self.news.jobs[self.uid]["status"], "Completed")

    def test_caps_and_legacy_hint_do_not_trigger_filing(self):
        b = self.b
        job = self.torrent()
        row = dict(job, state="error", message=b.LEGACY_INTERRUPTED)
        self.store.path.write_text(json.dumps({HASH: row}))
        self.store = b.Store(self.store.path)
        self.assertEqual(self.store.get(HASH)["message"], b.TORRENT_INTERRUPTED)
        with patch.object(b, "OBSERVE_JOBS", 0):
            self.check("unknown", "unknown", torrent=True)
        with patch.object(b, "OBSERVE_BYTES", 8):
            self.check("unknown", "unknown", torrent=True)
        with (
            patch.object(b, "OBSERVE_ENTRIES", 0),
            b.stage_torrent(job, [TORRENT["fuse_path"]]),
        ):
            self.check("matched", "unknown", torrent=True)
        self.assertEqual(len(self.calls), 2)
        b.FLODNI_TOKEN_FILE.unlink()
        self.check("unknown", "unknown", torrent=True)
        self.assertEqual(len(self.calls), 2)
        for key in ("MANIFEST_BYTES", "MANIFEST_JOBS"):
            self.queue(key.encode())
            with (
                patch.object(b, key, 0),
                patch.object(b, "submit_nzb", return_value=ANSWER),
            ):
                self.news.file(self.uid, b"fixture")
            self.assertTrue(self.folder.exists())
            self.assertEqual(self.news.jobs[self.uid]["status"], "Completed")
            self.assertFalse(self.companion.exists())

    def test_startup_is_bounded_nonblocking_and_detects_a_racing_removal(self):
        b = self.b
        started = threading.Event()
        resume = threading.Event()
        done = threading.Event()

        def slow(*args, **kwargs):
            self.assertFalse(self.news.lock.locked())
            self.assertFalse(self.store.lock.locked())
            started.set()
            resume.wait(2)
            return ANSWER

        def record(text):
            self.assertNotIn(self.uid, text)
            self.assertIn("incomplete", text)
            done.set()

        with patch.object(threading.Thread, "start") as launch:
            b.observe_at_startup(self.store, self.news)
            launch.assert_not_called()
        self.interrupt()
        with (
            patch.object(b, "local_catalog", side_effect=slow),
            patch.object(b, "log", side_effect=record),
        ):
            b.observe_at_startup(self.store, self.news)
            self.assertTrue(started.wait(1))
            self.news.remove({"value": self.uid})
            resume.set()
            self.assertTrue(done.wait(2))

    def test_torrent_tv_and_folder_ownership(self):
        b = self.b
        job = self.pending_job(self.store, HASH, "Privaté", "sonarr-cloud")
        self.store = b.Store(self.store.path)
        path = "tv/Private/Season.01/Private_S01E01_aaaaaaaa.mkv"
        self.reply = 200, [dict(TORRENT, fuse_path=path)]
        with b.stage_torrent(job, [path]) as folder:
            result = b.interrupted_report()
            self.assertEqual(result["groups"][0]["staging"], "matched")
            self.assertEqual(self.calls[-1][1], "/api/library/list?type=tv")
            other = "b" * 40
            suffix = folder.suffix
            for title in ("Privaté", "PRIVATÉ", "Private\u0301", "PRIVATE\u0301"):
                with self.subTest(owner=title):
                    self.store.persist(
                        other,
                        {
                            "hash": other,
                            "state": "stoppedUP",
                            "category": job["category"],
                            "name": title,
                            "content_path": str(folder.with_name(title + suffix)),
                            "files": [{"name": path.split("/")[-1], "size": 42}],
                        },
                    )
                    self.assertEqual(
                        b.interrupted_report()["groups"][0]["staging"], "conflict"
                    )
            self.store.persist(other, None)
            # Simulate both spellings on a case-sensitive volume, even on a
            # development machine that cannot create both directories.
            with (
                patch.object(
                    b, "audit_entries", return_value=[folder.name, folder.name.lower()]
                ),
                patch.object(
                    b, "staged_links", side_effect=[b.link_targets([path]), {}]
                ),
            ):
                self.assertEqual(
                    b.staged_evidence(job, [path], set(), b.Counter()), "conflict"
                )
            self.reply = 200, [dict(TORRENT, hash=HASH[:8])]
            self.assertEqual(b.interrupted_report()["groups"][0]["core"], "unknown")

    def test_offline_checks_stay_offline_and_do_not_recover(self):
        self.interrupt()
        for arg in ("--check-staging", "--staging-report"):
            with redirect_stdout(io.StringIO()), self.assertRaises(SystemExit):
                self.b.main([arg])
        self.assertFalse(self.calls)
        with (
            patch.object(self.b.sys, "stdin", io.StringIO("invalid-private")),
            self.assertRaises(SystemExit) as exc,
        ):
            self.b.main(["--interrupted-report", "--job-stdin"])
        self.assertNotIn("invalid-private", str(exc.exception))

    def test_alias_collision_in_expected_names_only_degrades_evidence(self):
        b = self.b
        answer = dict(
            ANSWER,
            files=[
                {"path": f"usenet/{UID}/É.mkv", "size": 1},
                {"path": f"usenet/{UID}/e\u0301.MKV", "size": 2},
            ],
        )
        self.queue()
        with (
            patch.object(b, "submit_nzb", return_value=answer),
            patch.object(b, "job_links") as stage,
        ):
            self.news.file(self.uid, b"fixture")
        self.assertEqual(self.news.jobs[self.uid]["status"], "Completed")
        self.assertFalse(self.companion.exists())
        stage.assert_called_once()

    def test_mismatched_companion_never_overwrites_or_blocks_new_staging(self):
        self.interrupt()
        raw = self.companion.read_bytes().replace(b"first.mkv", b"third.mkv")
        self.companion.write_bytes(raw)
        self.queue(b"later")
        with patch.object(self.b, "submit_nzb", return_value=ANSWER):
            self.news.file(self.uid, b"later")
        self.assertEqual(self.news.jobs[self.uid]["status"], "Completed")
        self.assertTrue((self.folder / "first.mkv").is_symlink())
        self.assertEqual(self.companion.read_bytes(), raw)
        self.assertFalse(self.news.manifests_paused)

    def test_intermediate_directory_link_never_authorizes_removal(self):
        self.interrupt()
        b = self.b
        outside = self.root / "other"
        outside.mkdir()
        b.LINK_ROOT.rename(outside / "staging")
        via = self.root / "alias"
        via.symlink_to(outside, target_is_directory=True)
        b.LINK_ROOT = via / "staging"
        leaf = b.job_folder(self.news.jobs[self.uid]) / "first.mkv"
        self.check("matched", "conflict")
        self.news.remove({"value": self.uid})
        self.assertTrue(leaf.is_symlink())

    def test_alias_spelling_never_authorizes_removal(self):
        self.interrupt()
        other = self.folder.with_name(self.folder.name.swapcase())
        self.folder.rename(other)
        self.check("matched", "conflict")
        self.news.remove({"value": self.uid})
        self.assertTrue((other / "first.mkv").is_symlink())
