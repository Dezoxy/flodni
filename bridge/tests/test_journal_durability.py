"""Job journal crash points and I/O failures using private temporary stores."""

import errno
import http.client
import json
import os
import signal
import stat
import subprocess
import sys
import threading
import urllib.parse
from pathlib import Path
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_readiness_checks import HASH, pack

TORRENT = "radarr-cloud"
NEWS = "sonarr-usenet"
GRABS = [(HASH, "Fixture", None, "magnet:?xt=fixture")]
ANSWER = {
    "id": "a" * 64,
    "files": [{"path": "usenet/" + "a" * 64 + "/Fixture.mkv", "size": 1}],
}


def crash():
    # A disposable child with no worker or upstream access. Kill it on either
    # side of a real syscall without running Python cleanup or flushing at exit.
    sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
    import flodni_bridge as b

    kind, stop = sys.argv[1:]
    store = b.Store(b.STATE_DIR / "torrents.json")
    news = b.Usenet("synthetic")
    sync, replace = os.fsync, os.replace

    def boundary(label, fn, *args, **kwargs):
        if stop == "before-" + label:
            os.kill(os.getpid(), signal.SIGKILL)
        fn(*args, **kwargs)
        if stop == "after-" + label:
            os.kill(os.getpid(), signal.SIGKILL)

    def sync_at(fd):
        label = "directory" if stat.S_ISDIR(os.fstat(fd).st_mode) else "file"
        boundary(label, sync, fd)

    def replace_at(*args, **kwargs):
        boundary("replace", replace, *args, **kwargs)

    with (
        patch.object(threading.Thread, "start"),
        patch.object(os, "fsync", sync_at),
        patch.object(os, "replace", replace_at),
    ):
        if kind == "torrent":
            store.claim(GRABS, TORRENT)
        else:
            news.add(NEWS, "Fixture.nzb", b"fixture")


def fail_sync(directory=True, code=errno.EIO, *, skip=0):
    sync = os.fsync

    def fail(fd):
        nonlocal skip
        if stat.S_ISDIR(os.fstat(fd).st_mode) == directory:
            if skip == 0:
                raise OSError(code, "private fixture")
            skip -= 1
        sync(fd)

    return patch.object(os, "fsync", fail)


class DurabilityChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.b = self.bridge
        (self.b.LINK_ROOT / NEWS).mkdir(parents=True)
        self.store = self.b.Store(self.root / "torrents.json")
        self.news = self.b.Usenet("synthetic")

    def torrent(self):
        with patch.object(threading.Thread, "start"):
            self.assertTrue(self.store.claim(GRABS, TORRENT))
        return self.store.torrents[HASH]

    def nzb(self, body=b"fixture"):
        with patch.object(threading.Thread, "start"):
            return self.news.add(NEWS, "Fixture.nzb", body)

    def consistent(self):
        self.assertEqual(self.store.torrents, json.loads(self.store.path.read_bytes()))
        self.assertEqual(self.news.jobs, json.loads(self.news.path.read_bytes()))
        self.assertNotIn("private fixture", repr(self.b.log.call_args_list))

    def test_killed_claim_reopens_only_the_visible_generation(self):
        for kind in ("torrent", "usenet"):
            for stop in (
                "before-file",
                "after-file",
                "before-replace",
                "after-replace",
                "before-directory",
                "after-directory",
            ):
                with self.subTest(kind=kind, stop=stop):
                    state = self.root / (kind + stop)
                    state.mkdir()
                    result = subprocess.run(
                        [
                            sys.executable,
                            "-B",
                            "-c",
                            "from test_journal_durability import crash; crash()",
                            kind,
                            stop,
                        ],
                        cwd=Path(__file__).resolve().parent,
                        env={**os.environ, "STATE_DIR": str(state)},
                        capture_output=True,
                        timeout=10,
                        check=False,
                    )
                    self.assertEqual(result.returncode, -signal.SIGKILL)
                    visible = stop in (
                        "after-replace",
                        "before-directory",
                        "after-directory",
                    )
                    with patch.object(self.b, "STATE_DIR", state):
                        if kind == "torrent":
                            rows = self.b.Store(state / "torrents.json").all()
                            self.assertEqual(
                                [r["message"] for r in rows],
                                [self.b.TORRENT_INTERRUPTED] if visible else [],
                            )
                        else:
                            rows = self.b.Usenet("synthetic").jobs.values()
                            self.assertEqual(
                                [r["status"] for r in rows],
                                ["Paused"] if visible else [],
                            )

    def test_file_sync_precedes_guard_and_replacement_precedes_parent_sync(self):
        steps = []
        sync = os.fsync
        path = self.store.path
        rows = {"sample": 1}

        def record(fd):
            if stat.S_ISDIR(os.fstat(fd).st_mode):
                self.assertTrue(os.path.samestat(os.fstat(fd), path.parent.stat()))
                self.assertEqual(json.loads(path.read_bytes()), rows)
                steps.append("directory")
            else:
                temp = next(path.parent.glob(".torrents-journal-*"))
                self.assertTrue(os.path.samestat(os.fstat(fd), temp.stat()))
                self.assertEqual(json.loads(temp.read_bytes()), rows)
                steps.append("file")
            sync(fd)

        def guard():
            self.assertEqual(json.loads(path.read_bytes()), {})
            steps.append("guard")
            return True

        with patch.object(os, "fsync", record):
            self.b.save_journal(path, rows, guard=guard)
        self.assertEqual(steps, ["file", "guard", "directory"])

    def test_before_replace_failures_allow_new_claims_without_leaks(self):
        for failure in (
            fail_sync(False),
            fail_sync(False, errno.ENOSPC),
            patch.object(
                os, "replace", side_effect=OSError(errno.ENOSPC, "private fixture")
            ),
        ):
            with failure:
                for submit in (self.torrent, self.nzb):
                    with self.assertRaises(OSError):
                        submit()
                self.assertEqual(self.store.all(), [])
                self.assertEqual(self.news.jobs, {})
                self.assertEqual(self.news.activity.values["slots_active"], 0)
                self.assertFalse(self.news.worker_ids)
                self.assertFalse(list(self.root.glob(".*-journal-*")))
                self.consistent()
        self.assertTrue(self.torrent())
        self.assertTrue(self.nzb())

    def test_directory_error_freezes_only_the_changed_journal_before_dedup(self):
        with fail_sync(), self.assertRaises(OSError):
            self.torrent()
        self.assertEqual(self.store.torrents[HASH]["state"], "metaDL")
        self.assertFalse(self.store.pending)
        for action in (self.torrent, lambda: self.store.remove(HASH), self.store.save):
            with self.assertRaises(OSError):
                action()
        first = self.nzb()
        with fail_sync(code=errno.ENOSPC), self.assertRaises(OSError):
            self.nzb(b"other")
        self.assertEqual(len(self.news.jobs), 2)
        with patch.object(self.b, "submit_nzb") as submit:
            self.news.file(first, b"fixture")
            submit.assert_not_called()
        for action in (
            self.nzb,
            lambda: self.news.remove({"value": first}),
            self.news.save,
        ):
            with self.assertRaises(OSError):
                action()
        self.assertEqual(self.news.activity.values["slots_active"], 0)
        self.assertEqual(self.news.activity.values["bridge_storage"], 1)
        self.assertFalse(self.news.worker_ids)
        self.consistent()
        self.assertEqual(self.b.Store(self.store.path).get(HASH)["state"], "error")
        self.assertEqual(
            [j["status"] for j in self.b.Usenet("synthetic").jobs.values()],
            ["Paused"] * 2,
        )

    def test_directory_failure_at_both_completions_preserves_new_links_and_rows(self):
        job = self.torrent()
        uid = self.nzb()
        with fail_sync(), self.assertRaises(OSError):
            self.store.complete(job, pack()["files"])
        # The private manifest is synced before link creation and completion.
        with fail_sync(skip=1), patch.object(self.b, "submit_nzb", return_value=ANSWER):
            self.news.file(uid, b"fixture")
        self.assertFalse(self.store.fail(job, "late"))
        self.assertEqual(self.store.torrents[HASH]["state"], "stoppedUP")
        self.assertEqual(self.news.jobs[uid]["status"], "Completed")
        self.assertEqual(self.news.activity.values["slots_active"], 0)
        self.assertEqual(
            len([p for p in self.b.LINK_ROOT.rglob("*.mkv") if p.is_symlink()]), 2
        )
        self.consistent()
        self.assertEqual(self.b.Store(self.store.path).torrents, self.store.torrents)
        self.assertEqual(self.b.Usenet("synthetic").jobs, self.news.jobs)

    def test_delete_never_cleans_links_or_reports_a_final_until_synced(self):
        self.store.complete(self.torrent(), pack()["files"])
        uid = self.nzb()
        with patch.object(self.b, "submit_nzb", return_value=ANSWER):
            self.news.file(uid, b"fixture")
        with patch.object(self.b.Bridge, "history") as history:
            for published in (False, True):
                with fail_sync(published):
                    with self.assertRaises(OSError):
                        self.store.remove(HASH, delete_files=True)
                    with self.assertRaises(OSError):
                        self.news.remove({"value": uid, "del_files": "1"})
                self.assertEqual(bool(self.store.torrents), not published)
                self.assertEqual(bool(self.news.jobs), not published)
                self.consistent()
            history.removed.assert_not_called()
        self.assertEqual(len(list(self.b.LINK_ROOT.rglob("*.mkv"))), 2)

    def test_guarded_commit_distinguishes_rollback_from_published_failure(self):
        self.b.TORRENT_READINESS = "enforce"
        store = self.b.Store(self.store.path)
        job = self.pending_job(store, HASH, "Fixture", "sonarr-cloud")
        store.defer(job, pack(), {"season": 1}, None)
        with patch.object(store.gate.checks, "submit", return_value=True):
            store.gate.tick()
        job = store.torrents[HASH]
        for published in (False, True):
            with fail_sync(published), self.assertRaises(OSError):
                store.complete(job, pack()["files"], verified=True)
            self.assertEqual(store.torrents, json.loads(store.path.read_bytes()))
            self.assertEqual(
                store.get(HASH)["state"], "stoppedUP" if published else "checkingDL"
            )
            self.assertEqual(len(list(self.b.LINK_ROOT.rglob("*.mkv"))), int(published))
        self.assertEqual(self.b.Store(store.path).torrents, store.torrents)

    def test_frozen_journal_rejects_late_workers_and_releases_capacity(self):
        job = self.torrent()
        uid = self.nzb()

        def during_probe(data):
            with fail_sync(), self.assertRaises(OSError):
                self.nzb(b"other")
            return ANSWER

        with patch.object(self.b, "submit_nzb", side_effect=during_probe):
            self.news.file(uid, b"fixture")
        self.assertEqual(self.news.jobs[uid]["status"], "Queued")
        self.assertEqual(self.news.activity.values["slots_active"], 0)
        self.assertFalse(self.news.worker_ids)
        with fail_sync(), self.assertRaises(OSError):
            self.store.save()
        self.assertFalse(self.store.complete(job, pack()["files"]))
        self.assertFalse(self.store.fail(job, "late"))
        with self.store.lock:
            self.store.hold_locked(job)
        with self.assertRaises(self.b.FilingCancelled):
            self.store.require_current(job)
        with patch.object(self.b, "file_torrent") as worker:
            self.store.drain()
            worker.assert_not_called()
        self.assertFalse(self.store.running)
        self.assertEqual(self.store.workers, 0)
        self.assertFalse(list(self.b.LINK_ROOT.rglob("*.mkv")))
        self.consistent()

    def test_enforced_attempt_cannot_resume_after_directory_failure(self):
        self.b.TORRENT_READINESS = "enforce"
        store = self.b.Store(self.store.path)
        job = self.pending_job(store, HASH, "Fixture", "sonarr-cloud")
        store.defer(job, pack(), {"season": 1}, None)
        with patch.object(store.gate.checks, "submit") as submit:
            with fail_sync():
                store.gate.tick()
            store.gate.tick()
            submit.assert_not_called()
        job = store.torrents[HASH]
        self.assertEqual(job["readiness"]["attempt"], 1)
        with store.lock:
            store.hold_locked(job)
        self.assertEqual(store.torrents, json.loads(store.path.read_bytes()))
        self.assertIs(store.torrents[HASH], job)

    def test_interrupted_hold_preserves_links_even_after_successful_restart(
        self,
    ):
        uid = self.nzb()
        link = self.b.job_folder(self.news.jobs[uid]) / "Fixture.mkv"
        link.parent.mkdir()
        link.symlink_to(self.b.CLOUD_ROOT + "/" + ANSWER["files"][0]["path"])
        with fail_sync(), self.assertRaises(OSError):
            self.b.Usenet("synthetic")
        self.assertTrue(link.is_symlink())
        self.assertEqual(
            json.loads(self.news.path.read_bytes())[uid]["status"], "Paused"
        )
        self.assertEqual(self.b.Usenet("synthetic").jobs[uid]["status"], "Paused")
        self.assertTrue(link.is_symlink())

    def test_only_authenticated_writes_report_paused_and_reads_stay_available(self):
        b = self.b
        b.Bridge.store = self.store
        b.Bridge.usenet = self.news
        b.Bridge.sessions.add("synthetic")
        self.enterContext(patch.object(b, "usenet_ready", return_value=True))
        submit = self.enterContext(patch.object(b, "submit_nzb"))
        worker = self.enterContext(patch.object(b, "file_torrent"))
        server = urllib.parse.urlsplit(self.serve(b.Bridge))

        def post(path, body=b"", content_type="application/x-www-form-urlencoded"):
            conn = http.client.HTTPConnection(server.hostname, server.port, timeout=3)
            try:
                conn.request(
                    "POST",
                    path,
                    body,
                    {"Cookie": "SID=synthetic", "Content-Type": content_type},
                )
                with conn.getresponse() as response:
                    return response.status, response.read()
            finally:
                conn.close()

        def torrent():
            return post(
                "/api/v2/torrents/add",
                urllib.parse.urlencode(
                    {"category": TORRENT, "urls": f"magnet:?xt=urn:btih:{HASH}"}
                ),
            )

        def nzb():
            return post(
                "/api?mode=addfile&apikey=synthetic&cat=" + NEWS,
                b'--test\r\nContent-Disposition: form-data; name="name"; filename="Fixture.nzb"\r\n\r\nfixture\r\n--test--\r\n',
                "multipart/form-data; boundary=test",
            )

        with fail_sync():
            self.assertEqual(torrent(), (500, b"journal writes paused until restart"))
            status, body = nzb()
            self.assertEqual(status, 500)
            self.assertEqual(
                json.loads(body),
                {"status": False, "error": "journal writes paused until restart"},
            )
        self.assertEqual(torrent()[0], 500)
        self.assertEqual(nzb()[0], 500)
        self.assertEqual(post("/api/v2/torrents/delete", b"hashes=all")[0], 500)
        self.assertEqual(post("/api?mode=queue&name=delete&apikey=synthetic")[0], 500)
        self.assertEqual(post("/api/v2/torrents/info")[0], 200)
        self.assertEqual(post("/api?mode=queue&apikey=synthetic")[0], 200)
        self.assertEqual(post("/health"), (200, b"ok"))
        self.assertEqual(post("/api?mode=queue&name=delete")[0], 403)
        self.assertIn("Torrent journal", str(b.log.call_args_list))
        self.assertIn("Usenet journal", str(b.log.call_args_list))
        submit.assert_not_called()
        worker.assert_not_called()
        self.consistent()

    def test_published_completion_skips_even_empty_folder_cleanup(self):
        job = self.torrent()
        with (
            patch.object(self.b, "remove_empty_directory") as cleanup,
            fail_sync(),
            self.assertRaises(OSError),
        ):
            self.store.complete(job, pack()["files"])
        cleanup.assert_not_called()

    def test_failed_probe_cannot_create_a_hold_or_clean_staging_after_pause(self):
        uid = self.nzb()
        other = self.nzb(b"other")

        def during_probe(data):
            with fail_sync(), self.assertRaises(OSError):
                self.news.remove({"value": other})
            raise TimeoutError

        with (
            patch.object(self.b, "submit_nzb", side_effect=during_probe),
            patch.object(self.b, "job_links") as cleanup,
        ):
            self.news.file(uid, b"fixture")
            self.news.file(other, b"other")
        cleanup.assert_not_called()
        self.assertEqual(self.news.activity.values["slots_active"], 0)
        self.assertEqual(list(self.news.jobs), [uid])
        self.assertEqual(self.news.jobs[uid]["status"], "Queued")
        self.consistent()

    def test_torrent_worker_drops_late_completion_after_pause(self):
        self.torrent()

        def during_request(*args, **kwargs):
            with fail_sync(), self.assertRaises(OSError):
                self.store.save()
            return pack()

        with (
            patch.object(self.b, "library_request", return_value={"type": "movie"}),
            patch.object(self.b, "request", side_effect=during_request) as request,
        ):
            self.store.drain()
        request.assert_called_once()
        self.assertEqual(self.store.workers, 0)
        self.assertEqual(self.store.running, set())
        self.assertEqual(self.store.get(HASH)["state"], "metaDL")
        self.assertFalse(list(self.b.LINK_ROOT.rglob("*.mkv")))
        self.consistent()

    def test_post_publish_terminal_failures_keep_rows_without_reporting_success(self):
        job = self.torrent()
        uid = self.nzb()
        with patch.object(self.b, "count") as count, fail_sync():
            with self.assertRaises(OSError):
                self.store.fail(job, "filing worker failed")
            with patch.object(self.b, "submit_nzb", side_effect=TimeoutError):
                self.news.file(uid, b"fixture")
        count.assert_not_called()
        self.assertEqual(self.store.torrents[HASH]["state"], "error")
        self.assertEqual(self.news.jobs[uid]["status"], "Paused")
        self.assertEqual(self.news.activity.values["slots_active"], 0)
        self.assertFalse(self.news.outcomes.pending)
        self.assertFalse(self.store.outcomes.pending)
        self.consistent()

    def test_cancelled_guard_cleans_only_the_opened_directory(self):
        state = self.root / "state"
        moved = self.root / "moved"
        state.mkdir()
        original = state / "jobs.json"
        original.write_bytes(b"{}")
        alias = []

        def cancel():
            temp = next(state.glob(".jobs-journal-*"))
            state.rename(moved)
            state.mkdir()
            temp.write_bytes(b"unrelated")
            alias.append(temp)
            return False

        with self.assertRaises(self.b.FilingCancelled):
            self.b.save_journal(original, {"sample": 1}, guard=cancel)
        self.assertEqual(alias[0].read_bytes(), b"unrelated")
        self.assertEqual(list(moved.iterdir()), [moved / original.name])
        self.assertEqual((moved / original.name).read_bytes(), b"{}")

    def test_failed_directory_open_and_failed_close_straddle_publication(self):
        with (
            patch.object(self.b, "open_directory", side_effect=PermissionError),
            self.assertRaises(PermissionError),
        ):
            self.torrent()
        self.assertFalse(self.store.paused)
        self.consistent()
        close = os.close

        def fail_close(fd):
            directory = stat.S_ISDIR(os.fstat(fd).st_mode)
            close(fd)
            if directory:
                raise OSError(errno.EIO, "private fixture")

        with patch.object(os, "close", fail_close), self.assertRaises(OSError):
            self.torrent()
        self.assertTrue(self.store.paused)
        self.assertIn(HASH, self.store.torrents)
        self.consistent()

    def test_substitution_before_or_during_guard_never_publishes_or_unlinks_alias(self):
        for parent in (False, True):
            for during_guard in (False, True):
                with self.subTest(parent=parent, during_guard=during_guard):
                    self.check_substitution(parent, during_guard)

    def check_substitution(self, parent, during_guard):
        state = self.root / f"state-{parent}-{during_guard}"
        state.mkdir()
        path = state / "jobs.json"
        path.write_bytes(b"{}")
        moved = state.with_suffix(".moved")
        alias = []
        guards = []

        def swap():
            temp = next(state.glob(".jobs-journal-*"))
            if parent:
                state.rename(moved)
                state.mkdir()
            else:
                temp.rename(state / "saved")
            temp.write_bytes(b"unrelated")
            alias.append(temp)

        def guard():
            guards.append(True)
            if during_guard:
                swap()
            return True

        sync = os.fsync

        def record(fd):
            sync(fd)
            if not during_guard and not stat.S_ISDIR(os.fstat(fd).st_mode):
                swap()

        with patch.object(os, "fsync", record), self.assertRaises(OSError):
            self.b.save_journal(path, {"sample": 1}, guard=guard)
        self.assertEqual(len(guards), int(during_guard))
        self.assertEqual(alias[0].read_bytes(), b"unrelated")
        self.assertEqual(((moved if parent else state) / path.name).read_bytes(), b"{}")
