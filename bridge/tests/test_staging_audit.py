"""Read-only, aggregate journal and staging checks."""

import contextlib
import io
import json
import os
from pathlib import Path
from unittest.mock import patch

from test_bridge import LocalBridgeTest


class StagingAudit(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.root = self.root.resolve()
        self.state = self.bridge.STATE_DIR = self.root / "state"
        self.links = self.bridge.LINK_ROOT = self.root / "links"
        self.state.mkdir()
        self.links.mkdir()
        self.torrents = self.state / "torrents.json"
        self.torrents.write_text("{}")
        self.usenet = self.state / "usenet.json"
        self.folder = self.links / "sonarr-cloud" / "Synthetic"
        uid = "a" * 32
        self.job = {
            "category": "sonarr-usenet",
            "nzo_id": uid,
            "digest": "b" * 64,
            "name": "Synthetic",
            "status": "Completed",
            "bytes": 12,
            "fail_message": "",
        }

    def torrent(self, key, name):
        return {
            "category": "sonarr-cloud",
            "hash": key,
            "state": "stoppedUP",
            "name": "Synthetic",
            "content_path": str(self.folder),
            "files": [{"name": name, "size": 1}],
        }

    def audit(self, code, **expected):
        counts = dict.fromkeys(
            [
                "referenced_folders",
                "missing_folders",
                "unreferenced_folders",
                "referenced_links",
                "missing_links",
                "unreferenced_links",
                "observed_usenet_links",
                "empty_usenet_folders",
                "unsafe",
                "unreadable",
            ],
            0,
        )
        counts.update(expected)
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            try:
                self.bridge.main(["--check-staging"])
            except SystemExit as exc:
                self.assertEqual(exc.code, code)
            else:
                self.assertEqual(code, 0)
        self.assertEqual(
            out.getvalue(), " ".join(f"{k}={v}" for k, v in counts.items()) + "\n"
        )
        self.assertEqual(err.getvalue(), "")
        self.bridge.log.assert_not_called()

    def snapshot(self):
        return {
            path: (
                path.lstat().st_mtime_ns,
                os.readlink(path) if path.is_symlink() else None,
                path.read_bytes() if path in (self.torrents, self.usenet) else None,
            )
            for path in self.root.rglob("*")
        }

    def test_shared_folder_and_cleanup_residue_are_unchanged(self):
        self.folder.mkdir(parents=True)
        rows = {}
        for key, name in (
            ("a" * 40, "First"),
            ("b" * 40, "Second"),
            ("c" * 40, "First"),
        ):
            rows[key] = self.torrent(key, name)
            if not (self.folder / name).is_symlink():
                (self.folder / name).symlink_to("/cloud/virtual/tv/" + name)
        rows["d" * 40] = {
            "category": "sonarr-cloud",
            "hash": "d" * 40,
            "state": "metaDL",
            "name": "Synthetic",
        }
        self.torrents.write_text(json.dumps(rows))
        self.usenet.write_text("{}")
        residue = self.bridge.job_folder(self.job)
        residue.mkdir(parents=True)
        (residue / "Old").symlink_to("/cloud/virtual/usenet/old/Old")
        before = self.snapshot()
        original_open = os.open

        def guard(name, flags, *, dir_fd=None):
            self.assertTrue(flags & os.O_NOFOLLOW)
            self.assertFalse(
                flags & (os.O_CREAT | os.O_WRONLY | os.O_RDWR | os.O_TRUNC)
            )
            self.assertTrue(
                flags & os.O_DIRECTORY or name in ("torrents.json", "usenet.json")
            )
            self.assertNotIn(str(name), ("cloud", "virtual", "/cloud/virtual"))
            return original_open(name, flags, dir_fd=dir_fd)

        with (
            patch("os.open", side_effect=guard),
            patch("os.stat", side_effect=AssertionError("media stat")),
            patch.object(
                Path, "open", side_effect=AssertionError("unexpected file access")
            ),
            patch.object(self.bridge, "Store", side_effect=AssertionError("startup")),
            patch.object(
                self.bridge.Usenet, "from_env", side_effect=AssertionError("startup")
            ),
        ):
            self.audit(
                1,
                referenced_folders=1,
                referenced_links=2,
                unreferenced_folders=1,
                unreferenced_links=1,
            )
        self.assertEqual(self.snapshot(), before)

    def test_missing_folder_and_link_and_extra_link(self):
        key = "a" * 40
        self.torrents.write_text(json.dumps({key: self.torrent(key, "Episode")}))
        self.audit(1, missing_folders=1, missing_links=1)
        self.folder.mkdir(parents=True)
        (self.folder / "Extra").symlink_to("/cloud/virtual/tv/Extra")
        self.audit(1, referenced_folders=1, missing_links=1, unreferenced_links=1)

    def test_usenet_journal_only_records_completed_folder(self):
        folder = self.bridge.job_folder(self.job)
        folder.mkdir(parents=True)
        self.audit(2, unreadable=1)
        self.usenet.write_text(json.dumps({self.job["nzo_id"]: self.job}))
        self.audit(1, referenced_folders=1, empty_usenet_folders=1)
        (folder / "Episode").symlink_to("/cloud/virtual/usenet/sample/Episode")
        self.audit(0, referenced_folders=1, observed_usenet_links=1)

    def test_symlinked_category_and_folder_are_skipped(self):
        outside = self.root / "outside"
        outside.mkdir()
        (outside / "Private").mkdir()
        self.folder.parent.symlink_to(outside)
        (self.links / "radarr-cloud").mkdir()
        (self.links / "radarr-cloud" / "Private").symlink_to(outside)
        self.audit(2, unsafe=2)

    def test_unsafe_leaf_and_escaped_target(self):
        self.folder.mkdir(parents=True)
        (self.folder / "Private").touch()
        (self.folder / "Escape").symlink_to("/cloud/virtual/../../Private")
        self.audit(2, unreferenced_folders=1, unsafe=2)

    def test_invalid_journal_never_reported_as_unreferenced(self):
        self.folder.mkdir(parents=True)
        key = "a" * 40
        job = self.torrent(key, "../Private")
        for raw in (
            json.dumps({key: job}),
            json.dumps(
                {key: {**self.torrent(key, "File"), "content_path": str(self.root)}}
            ),
            '{"Private": {}, "Private": {}}',
            '{"Private":',
        ):
            self.torrents.write_text(raw)
            self.audit(2, unsafe=1)
        self.torrents.write_text("{}")
        self.usenet.write_text('{"Private": {}}')
        self.audit(2, unsafe=1, unreferenced_folders=1)

    def test_incomplete_snapshot_and_limits(self):
        self.audit(0)
        self.folder.mkdir(parents=True)
        with patch("os.scandir", side_effect=PermissionError("Private")):
            self.audit(2, unreadable=1)
        with patch.object(self.bridge, "AUDIT_MAX_ENTRIES", 0):
            self.audit(2, unreadable=1)
        with patch.object(self.bridge, "AUDIT_MAX_BYTES", 1):
            self.audit(2, unreadable=1)

    def test_symlink_in_root_or_journal_is_never_followed(self):
        alias = self.root / "Private"
        alias.symlink_to(self.root)
        with patch.object(self.bridge, "STATE_DIR", alias / "state"):
            self.audit(2, unsafe=1)
        self.usenet.symlink_to(self.torrents)
        self.audit(2, unsafe=1)

    def test_missing_required_journal_or_interrupted_directory_scan(self):
        with patch.dict(os.environ, {"FLODNI_USENET_ENABLED": "1"}):
            self.audit(2, unreadable=1)
        self.folder.mkdir(parents=True)
        with patch("os.scandir", side_effect=FileNotFoundError("Private")):
            self.audit(2, unreadable=1)
        with patch.object(self.bridge, "STATE_DIR", self.links):
            self.audit(2, unreadable=1)

    def test_queued_usenet_row_and_links_are_not_recovered(self):
        self.job["status"] = "Queued"
        self.usenet.write_text(json.dumps({self.job["nzo_id"]: self.job}))
        folder = self.bridge.job_folder(self.job)
        folder.mkdir(parents=True)
        (folder / "New").symlink_to("/cloud/virtual/usenet/sample/New")
        before = self.snapshot()
        self.audit(1, unreferenced_folders=1, unreferenced_links=1)
        self.assertEqual(self.snapshot(), before)
