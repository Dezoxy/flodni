"""Startup must validate all torrent rows before making recovery visible."""

import json
import os
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest


class TorrentJournalChecks(LocalBridgeTest):
    first = "a" * 40
    second = "b" * 40

    def setUp(self):
        super().setUp()
        b = self.bridge
        self.path = self.root / "torrents.json"
        self.pending = b.Store.new_job(self.first, "Synthetic", "radarr-cloud")
        self.other = {**self.pending, "hash": self.second}
        self.completed = {
            **self.other,
            "state": "stoppedUP",
            "progress": 1,
            "size": 1,
            "completion_on": self.other["added_on"],
            "content_path": str(b.LINK_ROOT / "radarr-cloud" / "Synthetic"),
            "files": [{"name": "Sample.mkv", "size": 1}],
        }

    def refuse(self, raw):
        b = self.bridge
        self.path.write_bytes(raw)
        inode = self.path.stat().st_ino
        with (
            patch.object(b, "count") as count,
            patch.object(b, "DailyCounts") as stats,
            patch.object(b, "ReadinessGate") as gate,
            patch.object(b.Usenet, "from_env") as usenet,
            patch.object(b, "BridgeServer") as server,
            self.assertRaisesRegex(SystemExit, "^Bridge torrent state unavailable$"),
        ):
            b.main([])
        self.assertEqual(self.path.stat().st_ino, inode)
        self.assertEqual(self.path.read_bytes(), raw)
        self.assertFalse(b.LINK_ROOT.exists())
        for call in (count, stats, gate, usenet, server, b.log):
            call.assert_not_called()

    def refuse_last(self, row, key=None):
        rows = {self.first: self.pending, key or self.second: row}
        self.refuse(json.dumps(rows).encode())

    def test_interrupted_job_before_old_orphan_is_not_rewritten(self):
        self.refuse_last({"state": "error", "message": "no metadata after 300s"})

    def test_invalid_identity_and_job_fields_abort_before_recovery(self):
        for field in self.other:
            with self.subTest(missing=field):
                self.refuse_last({k: v for k, v in self.other.items() if k != field})
        for key in ("aa", "C" * 40, "x" * 40):
            with self.subTest(key=key):
                self.refuse_last({**self.other, "hash": key}, key)
        for field, values in {
            "hash": [self.first, None],
            "category": ["unknown", [], None],
            "state": ["uploading", {}, "stoppedUP"],
            "name": [None, [], 42, "\0", "\t", "\ud800"],
            "size": [-1, 2**63, 1.5, True, None, "1"],
            "added_on": [-1, 2**63, True, "1"],
            "message": [1, []],
            "progress": [True, -1, 1, 0.5],
            "files": [[]],
            "content_path": ["/outside"],
            "unexpected": ["private"],
        }.items():
            for value in values:
                with self.subTest(field=field, value=value):
                    self.refuse_last({**self.other, field: value})

    def test_completed_rows_must_have_safe_paths_and_consistent_files(self):
        job = self.completed
        for field in ("files", "name", "content_path", "added_on", "size"):
            with self.subTest(missing=field):
                self.refuse_last({k: v for k, v in job.items() if k != field})
        for field, values in {
            "content_path": [None, "/outside", job["content_path"] + "/.."],
            "completion_on": [True, -1],
            "progress": [0],
            "size": [2],
            "files": [
                None,
                {},
                [],
                [None],
                job["files"] * 2,
                [{"name": "Sample.mkv"}],
                [{"size": 1}],
                [{"name": "../outside", "size": 1}],
                [{"name": "Sample.mkv", "size": True}],
            ],
        }.items():
            for value in values:
                with self.subTest(field=field, value=value):
                    self.refuse_last({**job, field: value})

    def test_ambiguous_or_malformed_json_is_rejected_in_all_modes(self):
        row = json.dumps(self.pending)
        rows = json.dumps({self.first: self.pending})
        pending = json.dumps(
            {self.first: {**self.pending, "state": "checkingDL", "readiness": {}}}
        )
        for mode in ("0", "enforce"):
            self.bridge.TORRENT_READINESS = mode
            for raw in (
                "[]",
                "null",
                '{"private":null}',
                '{"private":',
                rows[:-1] + f', "{self.first}": {row}}}',
                rows.replace('"progress": 0', '"progress": 1, "progress": 0'),
                pending.replace("{}", '{"attempt": 0, "attempt": 1}'),
                '{"outer":' + "[" * 1500 + "]" * 1500 + "}",
            ):
                with self.subTest(mode=mode, raw=raw[:12]):
                    self.refuse(raw.encode())
            for value in ("NaN", "Infinity", "-Infinity", "1e9999"):
                with self.subTest(mode=mode, value=value):
                    self.refuse(rows.replace('"size": 0', '"size": ' + value).encode())
                    self.refuse(
                        pending.replace("{}", '{"attempt": ' + value + "}").encode()
                    )

    def test_wrong_file_types_are_never_followed_or_replaced(self):
        b = self.bridge
        target = self.root / "private"
        target.write_text("{}")
        self.path.symlink_to(target)
        for kind in ("symlink", "dangling", "directory", "fifo"):
            with self.subTest(kind=kind):
                if kind == "dangling":
                    target.unlink()
                elif kind == "directory":
                    self.path.unlink()
                    self.path.mkdir()
                elif kind == "fifo":
                    self.path.rmdir()
                    os.mkfifo(self.path)
                before = self.path.lstat()
                with self.assertRaisesRegex(
                    SystemExit, "^Bridge torrent state unavailable$"
                ):
                    b.main([])
                self.assertEqual(self.path.lstat().st_ino, before.st_ino)
                self.assertFalse(b.LINK_ROOT.exists())
                self.assertFalse((self.root / "stats.json").exists())

    def test_read_and_atomic_write_limits_match(self):
        b = self.bridge
        with patch.object(b, "AUDIT_MAX_BYTES", 8):
            self.refuse(b"{}       ")
            self.path.write_bytes(b"{}      ")
            store = b.Store(self.path)
            self.assertEqual(self.path.read_bytes(), b"{}")
            with self.assertRaises(OSError):
                store.persist(self.first, self.pending)
            self.assertEqual(store.all(), [])
            self.assertEqual(self.path.read_bytes(), b"{}")
            self.assertEqual(list(self.root.iterdir()), [self.path])

    def test_live_write_reserves_room_for_every_restart_transition(self):
        b = self.bridge
        rows = {
            self.first: self.pending,
            self.second: {**self.other, "state": "checkingDL"},
        }
        recovered = {
            self.first: {
                **self.pending,
                "state": "error",
                "message": "interrupted by a restart; grab it again",
            },
            self.second: b.Store.held(rows[self.second]),
        }
        limit = len(json.dumps(recovered, separators=(",", ":")).encode())
        store = b.Store(self.path)
        with patch.object(b, "AUDIT_MAX_BYTES", limit - 1), self.assertRaises(OSError):
            store.commit(rows)
        self.assertEqual(store.all(), [])
        self.assertEqual(self.path.read_bytes(), b"{}")
        with patch.object(b, "AUDIT_MAX_BYTES", limit):
            store.commit(rows)
            self.assertEqual(b.Store(self.path).torrents, recovered)
            self.assertEqual(self.path.stat().st_size, limit)

    def test_full_historical_journal_recovers_using_compact_utf8(self):
        b = self.bridge
        completed = {**self.completed, "name": "Árvíz"}
        for state, expected in (("metaDL", "error"), ("checkingDL", "stoppedDL")):
            rows = {
                self.first: {**self.pending, "state": state},
                self.second: completed,
            }
            raw = json.dumps(rows, indent=1).encode()
            self.path.write_bytes(raw)
            with (
                self.subTest(state=state),
                patch.object(b, "AUDIT_MAX_BYTES", len(raw)),
            ):
                for _ in range(2):
                    store = b.Store(self.path)
                    self.assertEqual(store.get(self.first)["state"], expected)
                    self.assertEqual(store.get(self.second), completed)
                    self.assertLessEqual(self.path.stat().st_size, len(raw))

    def test_recovery_that_cannot_fit_even_compactly_keeps_original(self):
        b = self.bridge
        raw = json.dumps({self.first: self.pending}, separators=(",", ":")).encode()
        self.path.write_bytes(raw)
        inode = self.path.stat().st_ino
        with (
            patch.object(b, "AUDIT_MAX_BYTES", len(raw)),
            patch.object(b, "count") as count,
            self.assertRaises(OSError),
        ):
            b.Store(self.path)
        count.assert_not_called()
        self.assertEqual(self.path.stat().st_ino, inode)
        self.assertEqual(self.path.read_bytes(), raw)
        self.assertEqual(list(self.root.iterdir()), [self.path])

    def test_historical_posix_folder_keeps_literal_backslash_inside_category(self):
        b = self.bridge
        folder = b.LINK_ROOT / "radarr-cloud" / "Legacy\\title"
        row = {**self.completed, "name": folder.name, "content_path": str(folder)}
        self.path.write_text(json.dumps({self.second: row}))
        self.assertEqual(b.Store(self.path).get(self.second), row)
        for path in (folder / ".." / "outside", folder.parent.parent / folder.name):
            self.refuse_last({**row, "content_path": str(path)})

    def test_legacy_blank_display_names_survive_two_restarts(self):
        rows = {
            self.first: {**self.pending, "name": ""},
            self.second: {**self.completed, "name": "  "},
        }
        self.path.write_text(json.dumps(rows))
        for _ in range(2):
            store = self.bridge.Store(self.path)
            self.assertEqual(store.get(self.first)["name"], "")
            self.assertEqual(store.get(self.second), rows[self.second])

    def test_legacy_completion_and_interrupted_grab_survive_two_restarts(self):
        b = self.bridge
        self.completed["name"] = "...Synthetic / display title"
        old = {
            k: v
            for k, v in self.completed.items()
            if k not in ("completion_on", "message")
        }
        self.path.write_text(json.dumps({self.first: self.pending, self.second: old}))
        with patch.object(b, "count") as count:
            for _ in range(2):
                store = b.Store(self.path)
                self.assertEqual(store.get(self.first)["state"], "error")
                self.assertEqual(store.get(self.second), old)
                self.assertEqual(
                    b.torrent_info(store.get(self.second))["completion_on"], -1
                )
            count.assert_called_once_with("radarr-cloud", interrupted=1)

    def test_blank_display_name_falls_back_to_hash_and_controls_are_refused(self):
        b = self.bridge
        store = b.Store(self.path)
        handler = SimpleNamespace(store=store, reply=lambda body: body)
        fields = {
            "category": "radarr-cloud",
            "urls": f"magnet:?xt=urn:btih:{self.first}&dn=%20",
        }
        with patch.object(store, "claim") as claim:
            self.assertEqual(b.Bridge.add(handler, fields, []), "Ok.")
            self.assertEqual(claim.call_args.args[0][0][1], self.first)
            fields["urls"] += "%00private"
            self.assertEqual(b.Bridge.add(handler, fields, []), "Fails.")
            claim.assert_called_once()

    def test_new_staging_folder_can_be_reloaded_with_path_like_display_name(self):
        b = self.bridge
        b.LINK_ROOT.mkdir()
        store = b.Store(self.path)
        job = self.pending_job(store, self.first, "Some / name\\title", "radarr-cloud")
        for size in (-1, 2**63):
            with self.assertRaises(ValueError):
                store.complete(job, [{"fuse_path": "movies/Sample.mkv", "size": size}])
        self.assertEqual(list(b.LINK_ROOT.iterdir()), [])
        row = store.complete(job, [{"fuse_path": "movies/Sample.mkv", "size": 1}])
        self.assertEqual(b.Store(self.path).get(self.first), row)
