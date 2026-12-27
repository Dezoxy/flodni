"""Read-only, aggregate journal and staging checks."""

import contextlib
import io
import json
import os
from pathlib import Path
from types import SimpleNamespace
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

    def report(self, code, library=None):
        args = ["--staging-report"]
        if library is not None:
            args.extend(["--library-root", str(library)])
        out, err = io.StringIO(), io.StringIO()
        with (
            contextlib.redirect_stdout(out),
            contextlib.redirect_stderr(err),
            self.assertRaises(SystemExit) as exc,
        ):
            self.bridge.main(args)
        self.assertEqual(exc.exception.code, code)
        self.assertEqual(err.getvalue(), "")
        self.bridge.log.assert_not_called()
        for private in (str(self.root), "Private", "Synthetic", "a" * 32):
            self.assertNotIn(private, out.getvalue())
        result = json.loads(out.getvalue())
        self.assertEqual(set(result), {"version", "counts", "library", "rows"})
        self.assertEqual(result["version"], 1)
        return result

    def test_report_exact_targets_shared_folder_and_idempotence(self):
        library = self.root / "Private"
        nested = library / "Shelf"
        nested.mkdir(parents=True)
        self.folder.mkdir(parents=True)
        rows = {}
        for key, name in (
            ("a" * 40, "First"),
            ("b" * 40, "Second"),
            ("c" * 40, "First"),
        ):
            rows[key] = self.torrent(key, name)
        self.torrents.write_text(json.dumps(rows))
        first = "/cloud/virtual/tv/Synthetic/Season.01/First.mkv"
        second = "/cloud/virtual/tv/Synthetic/Season.01/Second.mkv"
        (self.folder / "First").symlink_to(first)
        (self.folder / "Second").symlink_to(second)
        (nested / "Renamed.mkv").symlink_to(first)
        (nested / "Duplicate.mkv").symlink_to(first)
        (nested / "Wrong.mkv").symlink_to(second.replace("/tv/", "/tv//"))
        (nested / "Local.mkv").write_bytes(b"private media")
        (nested / "Loop").symlink_to(library)
        (nested / "Escape").symlink_to(self.folder)
        (nested / "Dangling").symlink_to("../Private")
        self.usenet.write_text(json.dumps({self.job["nzo_id"]: self.job}))
        news = self.bridge.job_folder(self.job)
        news.mkdir(parents=True)
        target = "/cloud/virtual/usenet/" + "a" * 64 + "/Private.mkv"
        (news / "Episode").symlink_to(target)
        (nested / "News").symlink_to(target)
        before = self.snapshot()
        original_open, original_stat = os.open, os.stat

        def guard(name, flags, *, dir_fd=None):
            self.assertTrue(flags & os.O_NOFOLLOW)
            self.assertFalse(
                flags & (os.O_CREAT | os.O_WRONLY | os.O_RDWR | os.O_TRUNC)
            )
            self.assertTrue(
                flags & os.O_DIRECTORY or name in ("torrents.json", "usenet.json")
            )
            self.assertNotIn(
                str(name), ("cloud", "virtual", "Loop", "Escape", "Local.mkv")
            )
            return original_open(name, flags, dir_fd=dir_fd)

        def metadata(name, *, dir_fd, follow_symlinks):
            self.assertFalse(follow_symlinks)
            self.assertNotIn("/", str(name))
            return original_stat(name, dir_fd=dir_fd, follow_symlinks=False)

        with (
            patch("os.open", side_effect=guard),
            patch("os.stat", side_effect=metadata),
            patch.object(Path, "open", side_effect=AssertionError("file access")),
            patch.object(
                self.bridge, "start_server", side_effect=AssertionError("startup")
            ),
        ):
            no_library = self.report(0)
            first_scan = self.report(0, library)
            self.assertEqual(self.report(0, library), first_scan)
        self.assertEqual(self.snapshot(), before)
        self.assertEqual((nested / "Local.mkv").read_bytes(), b"private media")
        self.assertEqual(no_library["library"], "not_requested")
        self.assertEqual(first_scan["library"], "scanned")
        self.assertEqual(first_scan["counts"]["referenced_links"], 2)
        self.assertEqual(first_scan["counts"]["referenced_folders"], 2)
        self.assertEqual(first_scan["counts"]["observed_usenet_links"], 1)
        self.assertTrue(
            all(
                r["library"] == "unknown"
                for r in no_library["rows"]
                if r["kind"] == "link"
            )
        )
        self.assertCountEqual(
            [
                (r["category"], r["journal"], r["library"], r["count"])
                for r in first_scan["rows"]
                if r["kind"] == "link"
            ],
            [
                ("sonarr-cloud", "matched", "matched", 1),
                ("sonarr-cloud", "matched", "unknown", 1),
                ("sonarr-usenet", "folder_only", "matched", 1),
            ],
        )

    def test_report_age_boundaries_and_missing_journal_entries(self):
        self.folder.mkdir(parents=True)
        day = 86400
        now = 1800000000
        for i, seconds in enumerate((-1, 0, day - 1, day, 7 * day, 30 * day, now)):
            link = self.folder / f"s{i}"
            link.symlink_to("/cloud/virtual/tv/Private.mkv")
            stamp = now - seconds
            os.utime(link, (stamp, stamp), follow_symlinks=False)
        os.utime(self.folder, (now - day, now - day))
        key = "a" * 40
        row = self.torrent(key, "Missing")
        self.torrents.write_text(json.dumps({key: row}))
        with patch.object(self.bridge.time, "time_ns", return_value=now * 10**9):
            report = self.report(1)
        self.assertEqual(report["counts"]["missing_links"], 1)
        self.assertEqual(report["counts"]["unreferenced_links"], 7)
        self.assertEqual(
            {(r["kind"], r["age"], r["journal"]): r["count"] for r in report["rows"]},
            {
                ("folder", "1_to_6d", "matched"): 1,
                ("link", "unknown", "unmatched"): 2,
                ("link", "under_1d", "unmatched"): 2,
                ("link", "1_to_6d", "unmatched"): 1,
                ("link", "7_to_29d", "unmatched"): 1,
                ("link", "30d_or_more", "unmatched"): 1,
                ("link", "unknown", "missing"): 1,
            },
        )
        row["content_path"] = str(self.folder.parent / "Missing")
        self.torrents.write_text(json.dumps({key: row}))
        report = self.report(1)
        self.assertEqual(
            {
                (r["kind"], r["age"])
                for r in report["rows"]
                if r["journal"] == "missing"
            },
            {("folder", "unknown"), ("link", "unknown")},
        )

    def test_report_skips_unverifiable_journals(self):
        self.folder.mkdir(parents=True)
        (self.folder / "Private").symlink_to("/cloud/virtual/tv/Private.mkv")
        for raw in ('{"Private":', '{"Private":null}', '{"x":{},"x":{}}'):
            self.torrents.write_text(raw)
            result = self.report(2)
            self.assertEqual(result["rows"], [])
            self.assertEqual(result["counts"]["unsafe"], 1)
        self.torrents.unlink()
        self.assertEqual(self.report(2)["counts"]["unreadable"], 1)

    def test_report_distinct_roots_and_no_follow(self):
        library = self.root / "Private"
        library.mkdir()
        (library / "Inside").mkdir()
        alias = self.root / "Alias"
        alias.symlink_to(library)
        for path in (
            "/",
            "relative",
            "",
            "/proc",
            "/dev",
            "/sys",
            "/cloud/virtual",
            "/cloud",
            "/cloud/virtual/Private",
            self.root,
            self.state,
            self.links,
            self.links / "sonarr-cloud",
            alias,
            alias / "Inside",
            library / "..",
            str(library) + "/./Inside",
            str(library) + "//Inside",
        ):
            with (
                self.subTest(path=path),
                patch("os.scandir", side_effect=AssertionError("traversal")),
            ):
                self.assertEqual(self.report(2, path)["library"], "incomplete")
        with patch.object(self.bridge, "CLOUD_ROOT", str(self.links)):
            self.assertEqual(self.report(2)["counts"]["unsafe"], 1)
        with patch.object(self.bridge, "STATE_DIR", self.links):
            self.assertEqual(self.report(2)["counts"]["unsafe"], 1)

    def test_report_incomplete_library_scan_never_claims_absence(self):
        self.folder.mkdir(parents=True)
        target = "/cloud/virtual/tv/Private.mkv"
        (self.folder / "Private").symlink_to(target)
        library = self.root / "Private"
        library.mkdir()
        (library / "First").symlink_to(target)
        (library / "Second").symlink_to(target)
        (library / "Third").symlink_to(target)
        (library / "Nested").mkdir()
        for name, value in (
            ("AUDIT_MAX_ENTRIES", 2),
            ("AUDIT_MAX_DEPTH", 0),
            ("AUDIT_MAX_TARGET_BYTES", 1),
        ):
            with self.subTest(name=name), patch.object(self.bridge, name, value):
                result = self.report(2, library)
                self.assertEqual(result["library"], "incomplete")
                self.assertEqual(result["counts"]["unreadable"], 1)
                self.assertEqual(
                    [r["library"] for r in result["rows"] if r["kind"] == "link"],
                    ["unknown"],
                )

    def test_report_never_matches_unsafe_or_normalized_targets(self):
        library = self.root / "Private"
        library.mkdir()
        self.folder.mkdir(parents=True)
        for i, target in enumerate(
            (
                "/cloud/virtual/tv//Private.mkv",
                "/cloud/virtual/tv/./Private.mkv",
                "/cloud/virtual/tv/../Private.mkv",
                "/cloud/virtual/Other/Private.mkv",
                "/cloud/virtual/usenet/bad/Private.mkv",
                "/other/Private.mkv",
            )
        ):
            (library / str(i)).symlink_to(target)
            (self.folder / str(i)).symlink_to(target)
        result = self.report(2, library)
        self.assertGreaterEqual(result["counts"]["unsafe"], 2)
        self.assertFalse(any(r["library"] == "matched" for r in result["rows"]))

    def test_report_unavailable_library_keeps_journal_evidence(self):
        self.folder.mkdir(parents=True)
        (self.folder / "Private").symlink_to("/cloud/virtual/tv/Private.mkv")
        report = self.report(2, self.root / "Missing")
        self.assertEqual(report["library"], "incomplete")
        self.assertEqual(report["counts"]["unreadable"], 1)
        self.assertEqual(report["counts"]["unreferenced_links"], 1)
        self.assertTrue(all(r["library"] == "unknown" for r in report["rows"]))

    def test_report_refuses_an_alias_of_a_protected_directory(self):
        library = self.root / "Private"
        library.mkdir()
        state, alias = self.state.stat(), library.stat()
        original = os.fstat

        def substitute(fd):
            info = original(fd)
            return state if os.path.samestat(info, alias) else info

        with (
            patch("os.fstat", side_effect=substitute),
            patch("os.scandir", side_effect=AssertionError("unexpected traversal")),
        ):
            report = self.report(2, library)
        self.assertEqual(report["library"], "incomplete")
        self.assertEqual(report["counts"]["unsafe"], 1)

    def test_report_refuses_changed_staging_link_and_invalid_job_shape(self):
        self.folder.mkdir(parents=True)
        link = self.folder / "Private"
        target = "/cloud/virtual/tv/Private.mkv"
        link.symlink_to(target)
        key = "a" * 40
        row = self.torrent(key, "Private")
        self.torrents.write_text(json.dumps({key: row}))
        library = self.root / "Private"
        library.mkdir()
        (library / "Renamed").symlink_to(target)
        original = os.readlink

        def swap(name, *, dir_fd):
            value = original(name, dir_fd=dir_fd)
            if name == "Private":
                replacement = self.root / "Changed"
                replacement.symlink_to("/cloud/virtual/tv/Changed.mkv")
                replacement.replace(link)
            return value

        with patch("os.readlink", side_effect=swap):
            report = self.report(2, library)
        self.assertFalse(any(r["library"] == "matched" for r in report["rows"]))
        row["files"][0]["size"] = None
        self.torrents.write_text(json.dumps({key: row}))
        self.assertEqual(self.report(2)["rows"], [])

    def test_report_rejects_multiply_linked_journals_before_read(self):
        self.usenet.write_text("{}")
        original = os.fdopen

        def guard(fd, *args, **kwargs):
            stream = original(fd, *args, **kwargs)
            if os.fstat(fd).st_nlink != 1:
                stream.read = lambda *_: self.fail("read a multiply linked journal")
            return stream

        for journal in (self.torrents, self.usenet):
            with self.subTest(journal=journal.name):
                extra = self.root / "Private"
                extra.hardlink_to(journal)
                self.audit(0)
                try:
                    with patch("os.fdopen", side_effect=guard):
                        self.assertEqual(self.report(2)["counts"]["unsafe"], 1)
                finally:
                    extra.unlink()

    def test_report_discards_directory_replacements_and_metadata_changes(self):
        library = self.root / "Private"
        nested = library / "Shelf"
        self.folder.mkdir(parents=True)
        nested.mkdir(parents=True)
        target = "/cloud/virtual/tv/Private.mkv"
        (self.folder / "Staged").symlink_to(target)
        (nested / "Imported").symlink_to(target)
        key = "a" * 40
        row = self.torrent(key, "Staged")
        self.torrents.write_text(json.dumps({key: row}))
        readlink, stat = os.readlink, os.stat

        def check(directory, change):
            moved = self.root / "Moved"
            before = directory.stat()
            trigger = "Imported" if directory in (nested, library) else "Staged"
            visited = False

            def mutate(name, *, dir_fd):
                nonlocal visited
                value = readlink(name, dir_fd=dir_fd)
                if name == trigger:
                    visited = True
                    if change == "replace":
                        directory.rename(moved)
                        directory.mkdir()
                return value

            def metadata(*args, **kwargs):
                info = stat(*args, **kwargs)
                if visited and change != "replace" and os.path.samestat(info, before):
                    # Isolate each clock, independent of filesystem timestamp resolution.
                    return SimpleNamespace(
                        st_dev=info.st_dev,
                        st_ino=info.st_ino,
                        st_mode=info.st_mode,
                        st_mtime_ns=info.st_mtime_ns + (change == "mtime"),
                        st_ctime_ns=info.st_ctime_ns + (change == "ctime"),
                        st_atime_ns=info.st_atime_ns + (change == "atime"),
                    )
                return info

            try:
                with (
                    patch("os.readlink", side_effect=mutate),
                    patch("os.stat", side_effect=metadata),
                ):
                    result = self.report(0 if change == "atime" else 2, library)
                self.assertTrue(visited)
                matches = any(r["library"] == "matched" for r in result["rows"])
                if change == "atime":
                    self.assertTrue(matches)
                else:
                    self.assertEqual(result["library"], "incomplete")
                    self.assertFalse(matches)
                    if trigger == "Staged":
                        self.assertEqual(result["counts"]["referenced_links"], 0)
            finally:
                if moved.exists():
                    directory.rmdir()
                    moved.rename(directory)

        for directory in (nested, library, self.folder, self.folder.parent, self.links):
            for change in ("replace", "mtime", "ctime", "atime"):
                with self.subTest(directory=directory.name, change=change):
                    check(directory, change)

    def test_report_rechecks_ancestor_bindings_only(self):
        library = self.root / "LibraryCopy" / "Private" / "Shelf"
        library.mkdir(parents=True)
        self.links = self.bridge.LINK_ROOT = self.root / "StagingCopy" / "In" / "Links"
        self.folder = self.links / "sonarr-cloud" / "Synthetic"
        self.folder.mkdir(parents=True)
        target = "/cloud/virtual/tv/Private.mkv"
        (library / "Imported").symlink_to(target)
        (self.folder / "Staged").symlink_to(target)
        key = "a" * 40
        self.torrents.write_text(json.dumps({key: self.torrent(key, "Staged")}))
        readlink = os.readlink

        def check(root, ancestor, replace):
            trigger = "Imported" if root == library else "Staged"
            moved = self.root / "Moved"
            visited = False

            def mutate(name, *, dir_fd):
                nonlocal visited
                value = readlink(name, dir_fd=dir_fd)
                if name == trigger:
                    visited = True
                    if replace:
                        ancestor.rename(moved)
                        root.mkdir(parents=True)
                    else:
                        (ancestor / "Unrelated").mkdir()
                return value

            try:
                with patch("os.readlink", side_effect=mutate):
                    report = self.report(2 if replace else 0, library)
                self.assertTrue(visited)
                matches = any(row["library"] == "matched" for row in report["rows"])
                self.assertEqual(matches, not replace)
                if replace:
                    self.assertEqual(report["library"], "incomplete")
                    if root == library:
                        self.assertEqual(report["counts"]["referenced_links"], 1)
                    else:
                        self.assertEqual(report["rows"], [])
            finally:
                if moved.exists():
                    ancestor.rename(self.root / f"Empty-{trigger}-{ancestor.name}")
                    moved.rename(ancestor)

        for root in (library, self.links):
            for ancestor in (root.parent, root.parent.parent):
                for replace in (False, True):
                    with self.subTest(
                        root=root.name, level=ancestor.name, replace=replace
                    ):
                        check(root, ancestor, replace)

    def test_report_discards_changed_state_and_journals(self):
        library = self.root / "Library"
        library.mkdir()
        self.folder.mkdir(parents=True)
        target = "/cloud/virtual/tv/Private.mkv"
        (library / "Imported").symlink_to(target)
        (self.folder / "Staged").symlink_to(target)
        key = "a" * 40
        row = self.torrent(key, "Staged")
        readlink = os.readlink

        def check(change, trigger):
            state = self.root / f"Copy-{change}-{trigger}" / "State"
            state.mkdir(parents=True)
            journal = state / "torrents.json"
            journal.write_text(json.dumps({key: row}))
            news = state / "usenet.json"
            news.write_text("{}")
            visited = False

            def mutate(name, *, dir_fd):
                nonlocal visited
                value = readlink(name, dir_fd=dir_fd)
                if name == trigger:
                    visited = True
                    if change in ("state", "ancestor"):
                        parent = state if change == "state" else state.parent
                        parent.rename(self.root / f"Moved-{change}-{trigger}")
                        state.mkdir(parents=True)
                        journal.write_text("{}")
                    elif change == "torrent":
                        journal.write_text("{}")
                    elif change == "usenet":
                        news.write_text("{ }")
                return value

            with (
                patch.object(self.bridge, "STATE_DIR", state),
                patch("os.readlink", side_effect=mutate),
            ):
                report = self.report(2, library)
            self.assertTrue(visited)
            self.assertEqual(report["rows"], [])
            self.assertEqual(report["library"], "incomplete")
            self.assertEqual({k for k, n in report["counts"].items() if n}, {"unsafe"})

        for trigger in ("Imported", "Staged"):
            for change in ("state", "ancestor", "torrent", "usenet"):
                with self.subTest(trigger=trigger, change=change):
                    check(change, trigger)
