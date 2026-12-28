"""Usenet recovery must never lose a claim or publish an unreadable journal."""

import json
import threading
import uuid
from unittest.mock import patch

from test_bridge import LocalBridgeTest


def compact(rows):
    return json.dumps(rows, separators=(",", ":"), ensure_ascii=False).encode()


class UsenetJournalChecks(LocalBridgeTest):
    category = "sonarr-usenet"
    first = "a" * 32
    second = "b" * 32
    title = "Á" * 80

    def setUp(self):
        super().setUp()
        self.path = self.root / "usenet.json"
        self.row = {
            "category": self.category,
            "nzo_id": self.first,
            "digest": "a" * 64,
            "name": self.title,
            "status": "Queued",
            "bytes": 0,
            "fail_message": "",
        }

    def refuse(self, raw):
        b = self.bridge
        self.path.write_bytes(raw)
        inode = self.path.stat().st_ino
        link = b.job_folder(self.row) / "fixture.mkv"
        link.parent.mkdir(parents=True, exist_ok=True)
        if not link.is_symlink():
            link.symlink_to(f"{b.CLOUD_ROOT}/usenet/fixture.mkv")
        with (
            patch.object(b, "usenet_enabled", return_value=True),
            patch.object(b, "usenet_key", return_value="synthetic"),
            patch.object(b, "count") as count,
        ):
            self.assertIsNone(b.Usenet.from_env())
        count.assert_not_called()
        self.assertIn("private job journal", b.log.call_args.args[0])
        self.assertEqual(self.path.stat().st_ino, inode)
        self.assertEqual(self.path.read_bytes(), raw)
        self.assertTrue(link.is_symlink())
        self.assertFalse((b.LINK_ROOT / "radarr-usenet").exists())
        self.assertFalse(list(self.root.glob(".usenet-journal-*")))

    def test_recovery_rejects_aliases_before_cleaning_completed_links(self):
        alias = self.first[:12] + "b" * 20
        for title, other in (
            ("Fixture", "Fixture"),
            ("Fixture", "fixture"),
            ("한", "한"),
            ("\u1fb2", "\u1f70\u03b9"),
        ):
            with self.subTest(title=title, other=other):
                self.row.update(name=title, status="Completed", bytes=10)
                queued = dict(
                    self.row,
                    nzo_id=alias,
                    status="Queued",
                    bytes=0,
                    digest="b" * 64,
                    name=other,
                )
                self.refuse(compact({self.first: self.row, alias: queued}))

    def test_same_prefix_can_still_use_another_name_or_category(self):
        alias = self.first[:12] + "b" * 20
        for change in ({"category": "radarr-usenet"}, {"name": "Other"}):
            with self.subTest(change=change):
                rows = {
                    self.first: self.row,
                    alias: dict(self.row, nzo_id=alias, **change),
                }
                self.path.write_bytes(compact(rows))
                self.assertEqual(len(self.bridge.Usenet("synthetic").jobs), 2)

    def test_new_id_avoids_existing_ids_folders_and_unclaimed_entries(self):
        b = self.bridge
        existing = dict(self.row, name="Fixture_", status="Completed", bytes=10)
        self.path.write_bytes(compact({self.first: existing}))
        news = b.Usenet("synthetic")
        old = b.job_folder(existing)
        old.mkdir(parents=True)
        link = old / "fixture.mkv"
        link.symlink_to(f"{b.CLOUD_ROOT}/usenet/fixture.mkv")
        alias = self.first[:12] + "b" * 20
        residue = "c" * 32
        orphan = b.job_folder(dict(existing, nzo_id=residue, name="fixture_"))
        orphan.symlink_to(self.root / "absent")
        ids = [uuid.UUID(hex=uid) for uid in (self.first, alias, residue, self.second)]
        with (
            patch.object(b.uuid, "uuid4", side_effect=ids) as generate,
            patch.object(threading, "Thread"),
        ):
            uid = news.add(self.category, "fixture?.nzb", b"new")
            self.assertEqual(uid, self.second)
            self.assertEqual(news.add(self.category, "other.nzb", b"new"), uid)
            self.assertEqual(generate.call_count, len(ids))
        reopened = b.Usenet("synthetic")
        self.assertEqual(reopened.jobs[self.first], existing)
        self.assertEqual(reopened.jobs[uid]["status"], "Paused")
        self.assertTrue(link.is_symlink())
        self.assertTrue(orphan.is_symlink())

    def test_id_exhaustion_preserves_job_and_releases_capacity(self):
        b = self.bridge
        existing = dict(self.row, status="Completed", bytes=10)
        self.path.write_bytes(compact({self.first: existing}))
        news = b.Usenet("synthetic")
        original = self.path.read_bytes()
        for candidate, name in (
            (self.first, "Different"),
            (self.first[:12] + "b" * 20, self.title),
        ):
            with (
                self.subTest(candidate=candidate),
                patch.object(
                    b.uuid, "uuid4", side_effect=[uuid.UUID(hex=candidate)] * 16
                ) as generate,
                patch.object(threading, "Thread") as thread,
            ):
                with self.assertRaises(OSError):
                    news.add(self.category, name + ".nzb", b"new")
                self.assertGreater(generate.call_count, 1)
                self.assertLessEqual(generate.call_count, 16)
                thread.assert_not_called()
                self.assertEqual(news.jobs, {self.first: existing})
                self.assertEqual(self.path.read_bytes(), original)
                self.assertEqual(news.activity.values["slots_active"], 0)
                self.assertTrue(news.slots.acquire(blocking=False))
                self.assertTrue(news.slots.acquire(blocking=False))
                news.slots.release()
                news.slots.release()

    def test_removed_id_stays_reserved_during_a_successful_probe(self):
        self.check_removed_id(None)

    def test_removed_id_stays_reserved_during_a_rejected_probe(self):
        self.check_removed_id(self.bridge.UnsupportedNZB("rejected"))

    def test_removed_id_stays_reserved_during_a_timed_out_probe(self):
        self.check_removed_id(TimeoutError())

    def check_removed_id(self, failure):
        b = self.bridge
        (b.LINK_ROOT / self.category).mkdir(parents=True)
        release = "f" * 64
        result = {
            "id": release,
            "files": [{"path": f"usenet/{release}/old.mkv", "size": 1}],
        }
        news = b.Usenet("synthetic")
        entered, resume = threading.Event(), threading.Event()

        def probe(_data):
            entered.set()
            if not resume.wait(5):
                raise TimeoutError
            if failure:
                raise failure
            return result

        ids = [
            uuid.UUID(hex=uid)
            for uid in (self.first, self.first, self.second, self.first)
        ]
        with patch.object(b.uuid, "uuid4", side_effect=ids):
            uid, run = self.enqueue(news, b"old")
            with patch.object(b, "submit_nzb", side_effect=probe):
                worker = threading.Thread(target=run)
                worker.start()
                try:
                    self.assertTrue(entered.wait(5))
                    news.remove({"value": uid})
                    new, finish = self.enqueue(news, b"replacement")
                    queued = self.path.read_bytes()
                finally:
                    resume.set()
                    worker.join(5)
            self.assertFalse(worker.is_alive())
            self.assertEqual(news.jobs[new]["status"], "Queued")
            self.assertEqual(new, self.second)
            self.assertEqual(self.path.read_bytes(), queued)
            self.assertFalse(b.job_folder(news.jobs[new]).exists())
            self.assertEqual(news.activity.values["slots_active"], 1)
            reused, drain = self.enqueue(news, b"unrelated")
            self.assertEqual(reused, uid)
        news.remove({"value": reused})
        drain()
        with patch.object(b, "submit_nzb", side_effect=TimeoutError):
            finish()
        self.assertEqual(news.jobs[new]["status"], "Paused")
        news.remove({"value": new})
        self.assertEqual(news.activity.values["slots_active"], 0)

    def test_strict_reader_rejects_even_identical_duplicate_keys(self):
        raw = compact({self.first: self.row})
        for case, bad in {
            "id": raw[:-1] + b"," + raw[1:],
            "field": raw.replace(b'"bytes":0', b'"bytes":0,"by\\u0074es":0'),
            "utf8": raw.replace(self.title.encode(), b"\xff"),
            "truncated": raw[:-1],
            "nesting": raw[:-1] + b',"other":' + b"[" * 1500 + b"]" * 1500 + b"}",
            "invalid last job": raw[:-1] + b',"private":{}}',
            "not finite": raw.replace(b'"bytes":0', b'"bytes":NaN'),
        }.items():
            with self.subTest(case=case):
                self.refuse(bad)

    def test_read_limit_and_no_follow(self):
        b = self.bridge
        with patch.object(b, "AUDIT_MAX_BYTES", 3):
            self.refuse(b"{}  ")
            self.path.write_bytes(b"{} ")
            self.assertEqual(b.Usenet("synthetic").jobs, {})
        target = self.root / "other"
        self.path.rename(target)
        self.path.symlink_to(target)
        with self.assertRaises(OSError):
            b.Usenet("synthetic")
        self.assertTrue(self.path.is_symlink())
        self.assertEqual(target.read_bytes(), b"{}")

    def test_legacy_recovery_checks_compact_utf8_before_cleanup(self):
        b = self.bridge
        legacy = dict(
            self.row,
            nzo_id=self.second,
            status="Failed",
            fail_message=b.USENET_TEMPORARY,
        )
        raw = compact({self.first: self.row, self.second: legacy})
        expected = {
            self.first: dict(
                self.row, status="Paused", fail_message=b.USENET_INTERRUPTED
            ),
            self.second: dict(legacy, status="Paused"),
        }
        limit = len(compact(expected))
        with patch.object(b, "AUDIT_MAX_BYTES", limit - 1):
            self.refuse(raw)
        with patch.object(b, "_journal_stream", side_effect=PermissionError):
            self.refuse(raw)
        with patch.object(b, "AUDIT_MAX_BYTES", limit):
            self.assertEqual(b.Usenet("synthetic").jobs, expected)
            self.assertEqual(self.path.read_bytes(), compact(expected))
            self.assertEqual(b.Usenet("synthetic").jobs, expected)

    def enqueue(self, news, payload):
        with patch.object(threading, "Thread") as thread:
            uid = news.add(self.category, self.title + ".nzb", payload)
        call = thread.call_args.kwargs
        return uid, lambda: call["target"](*call["args"])

    def test_two_live_jobs_reserve_space_for_both_holds_and_restart(self):
        b = self.bridge
        news = b.Usenet("synthetic")
        held = dict(self.row, status="Paused", fail_message=b.USENET_TEMPORARY)
        limit = len(
            compact({self.first: held, self.second: dict(held, nzo_id=self.second)})
        )
        with patch.object(b, "AUDIT_MAX_BYTES", limit - 1):
            uid, run = self.enqueue(news, b"one")
            original = self.path.read_bytes()
            with (
                patch.object(threading, "Thread") as thread,
                self.assertRaises(OSError),
            ):
                news.add(self.category, self.title + ".nzb", b"two")
            call = thread.call_args.kwargs
            with patch.object(b, "submit_nzb") as submit:
                call["target"](*call["args"])
                submit.assert_not_called()
            self.assertEqual(list(news.jobs), [uid])
            self.assertEqual(list(news.admitted_at), [uid])
            self.assertEqual(self.path.read_bytes(), original)
            self.assertEqual(news.activity.values["slots_active"], 1)
            self.assertEqual(news.activity.values["journal_failure"], 1)
        with patch.object(b, "AUDIT_MAX_BYTES", limit):
            other, finish = self.enqueue(news, b"two")
            queued = self.path.read_bytes()
            self.assertLessEqual(len(queued), limit)
            # Exercise an independent crash snapshot, then resume both workers.
            recovered = b.Usenet("synthetic")
            self.assertEqual(set(recovered.jobs), {uid, other})
            for job in recovered.jobs.values():
                self.assertEqual(job["fail_message"], b.USENET_INTERRUPTED)
            self.path.write_bytes(queued)
            with patch.object(b, "submit_nzb", side_effect=TimeoutError):
                run()
                finish()
            self.assertEqual(news.activity.values["slots_active"], 0)
            self.assertEqual(self.path.stat().st_size, limit)
            self.assertEqual(b.Usenet("synthetic").jobs, news.jobs)

    def test_maximum_core_completion_and_out_of_range_size(self):
        b = self.bridge
        (b.LINK_ROOT / self.category).mkdir(parents=True)
        news = b.Usenet("synthetic")
        held = dict(self.row, status="Paused", fail_message=b.USENET_TEMPORARY)
        release = "f" * 64
        maximum = 2**63 - 1
        files = [
            {"path": f"usenet/{release}/{i}.mkv", "size": maximum} for i in range(64)
        ]
        with (
            patch.object(b, "AUDIT_MAX_BYTES", len(compact({self.first: held}))),
            patch.object(b, "submit_nzb", return_value={"id": release, "files": files}),
        ):
            uid, run = self.enqueue(news, b"one")
            run()
            finished = b.Usenet("synthetic").jobs[uid]
            self.assertEqual(finished["status"], "Completed")
            self.assertEqual(finished["bytes"], maximum * 64)
            news.remove({"value": uid, "del_files": "1"})
            files[0]["size"] += 1
            other, run = self.enqueue(news, b"two")
            run()
            self.assertEqual(b.Usenet("synthetic").jobs[other]["status"], "Paused")
            self.assertEqual(news.activity.values["core_malformed"], 1)
