"""Offline per-attempt evidence, with filenames confined to an explicit preview."""

import io
import json
import os
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import patch

from test_bridge import LocalBridgeTest


class UsenetPreview(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.root = self.root.resolve()
        b = self.b = self.bridge
        b.STATE_DIR = self.root / "state"
        b.LINK_ROOT = self.root / "staging"
        b.STATE_DIR.mkdir()
        self.journal = b.STATE_DIR / "usenet.json"
        self.companion = b.STATE_DIR / b.MANIFEST_FILE
        self.uid = "a" * 32
        self.release = "b" * 64
        self.job = {
            "category": "sonarr-usenet",
            "nzo_id": self.uid,
            "digest": "c" * 64,
            "name": "Private",
            "status": "Completed",
            "bytes": 12,
            "fail_message": "",
        }
        self.missing = 'Épisode "2".mp4'
        self.record = {"id": self.release, "files": {"One.mkv": 5, self.missing: 7}}
        self.save()
        self.folder = b.job_folder(self.job)
        self.folder.mkdir(parents=True)
        self.prefix = f"{b.CLOUD_ROOT}/usenet/{self.release}/"
        self.link = self.folder / "One.mkv"
        self.link.symlink_to(self.prefix + "One.mkv")

    def save(self):
        self.journal.write_text(json.dumps({self.uid: self.job}))
        record = self.record | {
            "attempt": self.b.attempt_fingerprint(self.job, self.record)
        }
        self.companion.write_text(
            json.dumps({"version": 1, "jobs": {self.uid: record}})
        )
        self.companion.chmod(0o600)

    def preview(self, code, *, selected=None, names=None, withheld=0, **expected):
        out, err = io.StringIO(), io.StringIO()
        args = ["--usenet-link-preview"]
        if selected is not None:
            args.append("--job-stdin")
        with (
            patch("sys.stdin", io.StringIO(selected or "")),
            patch("socket.socket", side_effect=AssertionError("network")),
            patch.object(self.b, "Store", side_effect=AssertionError("startup")),
            patch.object(
                self.b.Usenet, "from_env", side_effect=AssertionError("startup")
            ),
            patch.object(self.b, "flodni_auth", side_effect=AssertionError("token")),
            patch.object(self.b, "usenet_key", side_effect=AssertionError("key")),
            redirect_stdout(out),
            redirect_stderr(err),
            self.assertRaises(SystemExit) as result,
        ):
            self.b.main(args)
        self.assertEqual(result.exception.code, code)
        self.assertEqual(err.getvalue(), "")
        self.b.log.assert_not_called()
        self.assertTrue(out.getvalue().isascii())
        counts = dict.fromkeys(
            [
                "completed",
                "held",
                "unknown_jobs",
                "missing_folders",
                "missing_links",
                "matched_links",
                "wrong_targets",
                "unverified_targets",
                "aliases",
                "conflicts",
                "unexpected",
                "incomplete",
            ],
            0,
        )
        counts.update(expected)
        report = {"version": 1, "counts": counts}
        if names is not None:
            report["missing_basenames"] = names
            report["withheld"] = withheld
        self.assertEqual(json.loads(out.getvalue()), report)

    def snapshot(self):
        result = {}
        for path in self.root.rglob("*"):
            info = path.lstat()
            result[path] = (
                info.st_ino,
                info.st_mtime_ns,
                info.st_ctime_ns,
                os.readlink(path) if path.is_symlink() else None,
                path.read_bytes() if path in (self.journal, self.companion) else None,
            )
        return result

    def test_partial_exact_and_missing_folder_read_only(self):
        before = self.snapshot()
        original_open, original_stat = os.open, os.stat

        def guard(name, flags, *, dir_fd=None):
            self.assertTrue(flags & os.O_NOFOLLOW)
            self.assertFalse(
                flags & (os.O_CREAT | os.O_WRONLY | os.O_RDWR | os.O_TRUNC)
            )
            self.assertTrue(
                flags & os.O_DIRECTORY or name in ("usenet.json", self.b.MANIFEST_FILE)
            )
            self.assertNotIn(str(name), ("cloud", "virtual", self.b.CLOUD_ROOT))
            return original_open(name, flags, dir_fd=dir_fd)

        def guard_stat(name, *, dir_fd=None, follow_symlinks=True):
            self.assertFalse(follow_symlinks)
            self.assertIsNotNone(dir_fd)
            return original_stat(name, dir_fd=dir_fd, follow_symlinks=False)

        with (
            patch("os.open", side_effect=guard),
            patch.object(Path, "open", side_effect=AssertionError("unscoped read")),
            patch("os.stat", side_effect=guard_stat),
        ):
            self.preview(1, completed=1, matched_links=1, missing_links=1)
            self.preview(
                1,
                selected=self.uid.upper() + "\n",
                names=[self.missing],
                completed=1,
                matched_links=1,
                missing_links=1,
            )
        self.assertEqual(before, self.snapshot())
        (self.folder / self.missing).symlink_to(self.prefix + self.missing)
        self.preview(0, selected=self.uid, names=[], completed=1, matched_links=2)
        self.folder.rename(self.root / "elsewhere")
        self.preview(
            1,
            selected=self.uid,
            names=["One.mkv", self.missing],
            completed=1,
            missing_folders=1,
            missing_links=2,
        )

    def test_selection_is_exact_and_isolated(self):
        other = self.uid[:-1] + "b"
        job = self.job | {"nzo_id": other, "name": "Private 2"}
        self.journal.write_text(json.dumps({self.uid: self.job, other: job}))
        self.preview(2, completed=2, matched_links=1, missing_links=1, unknown_jobs=1)
        self.preview(2, selected=f"{self.uid}\n{other}\n", incomplete=1)
        self.preview(2, selected=self.uid + "\n\n", incomplete=1)
        self.preview(2, selected=self.uid + "\n ", incomplete=1)
        self.preview(2, selected=other, completed=1, unknown_jobs=1)
        self.preview(2, selected="f" * 32, unknown_jobs=1)
        self.preview(
            1,
            selected=self.uid,
            names=[self.missing],
            completed=1,
            matched_links=1,
            missing_links=1,
        )
        for invalid in ("", "private", self.uid[:-1], self.uid + "a" * 1000):
            self.preview(2, selected=invalid, incomplete=1)

    def test_held_or_inconsistent_status_is_never_actionable(self):
        self.job.update(status="Paused", fail_message=self.b.USENET_INTERRUPTED)
        self.save()
        self.preview(2, selected=self.uid, held=1)
        self.job["status"] = "Completed"
        self.save()
        self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)

    def test_failed_and_in_flight_jobs_never_supply_names(self):
        self.job.update(status="Failed", fail_message=self.b.USENET_REJECTED)
        self.save()
        self.preview(0)
        self.preview(2, selected=self.uid, unknown_jobs=1)
        self.job.update(status="Queued", fail_message="")
        self.save()
        self.preview(2, unknown_jobs=1)

    def test_wrong_unverified_and_conflicting_targets_withhold_names(self):
        self.link.rename(self.root / "saved")
        for target, reason in (
            (self.prefix + "Other.mkv", "wrong_targets"),
            (self.prefix.replace(self.release, "d" * 64) + "One.mkv", "wrong_targets"),
            ("One.mkv", "unverified_targets"),
            (self.prefix + "./One.mkv", "unverified_targets"),
            ("/unsupported", "unverified_targets"),
        ):
            with self.subTest(target=target):
                self.link.symlink_to(target)
                self.preview(2, selected=self.uid, completed=1, **{reason: 1})
                self.link.unlink()
        self.link.mkdir()
        (self.link / "hidden.mkv").symlink_to(self.prefix + "hidden.mkv")
        self.preview(2, selected=self.uid, completed=1, conflicts=1)

    def test_extra_and_alias_spellings_block_the_entire_job(self):
        extra = self.folder / "PrivateExtra.mkv"
        extra.symlink_to(self.prefix + self.missing)
        self.preview(2, selected=self.uid, completed=1, unexpected=1)
        extra.rename(self.folder / self.missing.lower())
        self.preview(2, selected=self.uid, completed=1, aliases=1)
        self.folder.rename(self.folder.with_name(self.folder.name.lower()))
        self.preview(2, selected=self.uid, completed=1, aliases=1)
        self.folder.parent.rename(self.folder.parent.with_name("SONARR-USENET"))
        self.preview(2, selected=self.uid, completed=1, aliases=1)

    def test_canonical_alias_before_casefold_blocks_missing_folder(self):
        self.job["name"] = "\u1fb2"
        self.save()
        # Emulate exact spelling on a case-sensitive filesystem even when
        # the test volume normalizes or equates the two spellings itself.
        entries = self.b.audit_entries
        alias = self.folder.name.replace("Private", "\u03b1\u0345\u0300")

        def on_disk(fd, budget):
            for name in entries(fd, budget):
                yield alias if name == self.folder.name else name

        with patch.object(self.b, "audit_entries", side_effect=on_disk):
            self.preview(2, selected=self.uid, completed=1, aliases=1)

    def test_canonical_aliases_in_saved_basenames_are_unknown(self):
        self.record["files"] = {
            "One.mkv": 5,
            "\u1fb2.mp4": 3,
            "\u03b1\u0345\u0300.mp4": 4,
        }
        self.save()
        self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)

    def test_distinct_accents_and_compatibility_spellings_remain_exact(self):
        names = ["\u03b1\u0345\u0300.mp4", "\u03b1\u1f76.mp4", "A.mp4", "\uff21.mp4"]
        self.record["files"] = {"One.mkv": 8, **dict.fromkeys(names, 1)}
        self.save()
        self.preview(
            1,
            selected=self.uid,
            completed=1,
            matched_links=1,
            missing_links=4,
            names=sorted(names),
        )

    def test_unexpected_visible_or_hardlinked_alias(self):
        alias = self.folder / 'E\u0301pisode "2".mp4'
        alias.symlink_to(self.prefix + self.missing)
        self.preview(2, selected=self.uid, completed=1, aliases=1)
        alias.unlink()
        os.link(self.link, self.root / "other", follow_symlinks=False)
        self.preview(2, selected=self.uid, completed=1, conflicts=1)

    def test_filesystem_equates_additional_spellings(self):
        original = os.stat

        def lookup(name, **kwargs):
            return original(self.link.name if name == self.missing else name, **kwargs)

        with patch("os.stat", side_effect=lookup):
            self.preview(2, selected=self.uid, completed=1, aliases=1)

    def test_category_must_exist_and_roots_must_be_safe(self):
        with patch.object(self.b, "CLOUD_ROOT", str(self.b.LINK_ROOT)):
            self.preview(2, selected=self.uid, incomplete=1)
        with patch.object(self.b, "CLOUD_ROOT", "/cloud/./virtual"):
            self.preview(2, selected=self.uid, incomplete=1)
        self.folder.parent.rename(self.root / "saved")
        self.preview(2, selected=self.uid, incomplete=1)

    def test_withheld_identifiers_keep_verified_counts(self):
        self.record["files"] = {
            "One.mkv": 5,
            self.uid + ".mkv": 1,
            self.release + ".mp4": 2,
            self.missing: 4,
        }
        self.save()
        self.preview(1, completed=1, matched_links=1, missing_links=3)
        self.preview(
            1,
            selected=self.uid,
            names=[self.missing],
            withheld=2,
            completed=1,
            matched_links=1,
            missing_links=3,
        )

    def test_other_category_same_title_and_missing_names_are_isolated(self):
        other = "d" * 32
        job = self.job | {"nzo_id": other, "category": "radarr-usenet"}
        self.journal.write_text(json.dumps({self.uid: self.job, other: job}))
        doc = json.loads(self.companion.read_bytes())
        record = {"id": self.release, "files": {"One.mkv": 4, "Other.mp4": 8}}
        doc["jobs"][other] = record | {
            "attempt": self.b.attempt_fingerprint(job, record)
        }
        self.companion.write_text(json.dumps(doc))
        self.b.job_folder(job).parent.mkdir()
        self.preview(
            1, completed=2, matched_links=1, missing_folders=1, missing_links=3
        )
        self.preview(
            1,
            selected=other,
            names=["One.mkv", "Other.mp4"],
            completed=1,
            missing_folders=1,
            missing_links=2,
        )
        self.preview(
            1,
            selected=self.uid,
            names=[self.missing],
            completed=1,
            matched_links=1,
            missing_links=1,
        )

    def test_symlink_inputs_and_unbound_record(self):
        self.journal.write_text(json.dumps({self.uid: self.job}))
        doc = json.loads(self.companion.read_bytes())
        doc["jobs"]["d" * 32] = doc["jobs"].pop(self.uid)
        self.companion.write_text(json.dumps(doc))
        self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
        self.save()
        for path in (
            self.companion,
            self.journal,
            self.folder.parent,
            self.b.LINK_ROOT,
            self.b.STATE_DIR,
        ):
            with self.subTest(path=path):
                saved = self.root / "saved"
                path.rename(saved)
                path.symlink_to(saved)
                if path == self.companion:
                    self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
                else:
                    self.preview(2, selected=self.uid, incomplete=1)
                path.unlink()
                saved.rename(path)

    def test_manifest_and_job_integrity(self):
        self.companion.rename(self.root / "saved")
        self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
        self.save()
        for change in ({"digest": "e" * 64}, {"bytes": 11}, {"name": "Changed"}):
            self.journal.write_text(json.dumps({self.uid: self.job | change}))
            self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
        self.save()
        self.companion.chmod(0o644)
        self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
        self.companion.chmod(0o600)
        raw = self.companion.read_text()
        for bad in (
            "{}",
            raw.replace('{"version":', '{"version": 1, "version":'),
            raw.replace("One.mkv", "Nested/One.mkv"),
        ):
            self.companion.write_text(bad)
            self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
        for name in ("one.MKV", "One.mkv/other.mkv", "One.mkv\n.mp4"):
            self.record["files"] = {"One.mkv": 5, name: 7}
            self.save()
            self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
        self.journal.write_text('{"same": {}, "same": {}}')
        self.preview(2, selected=self.uid, incomplete=1)

    def test_unsafe_directory_and_duplicate_ownership(self):
        saved = self.root / "saved"
        self.folder.rename(saved)
        self.folder.symlink_to(saved, target_is_directory=True)
        self.preview(2, selected=self.uid, completed=1, conflicts=1)
        other = self.uid[:-1] + "d"
        self.journal.write_text(
            json.dumps(
                {
                    self.uid: self.job,
                    other: self.job | {"nzo_id": other, "name": "PRIVATE"},
                }
            )
        )
        self.preview(2, selected=self.uid, incomplete=1)

    def test_limits_discard_partial_results(self):
        for limit in (
            "AUDIT_MAX_BYTES",
            "MANIFEST_BYTES",
            "AUDIT_MAX_ENTRIES",
            "AUDIT_MAX_TARGET_BYTES",
        ):
            with self.subTest(limit=limit), patch.object(self.b, limit, 1):
                if limit == "MANIFEST_BYTES":
                    self.preview(2, selected=self.uid, completed=1, unknown_jobs=1)
                else:
                    self.preview(2, selected=self.uid, incomplete=1)

    def test_replacements_discard_all_names_and_counts(self):
        original = os.readlink
        for path in (self.journal, self.companion, self.link, self.folder):

            def change(name, *, dir_fd=None, path=path):
                target = original(name, dir_fd=dir_fd)
                if path == self.link:
                    self.link.rename(self.root / "old-link")
                    self.link.symlink_to(target)
                elif path == self.folder:
                    self.folder.rename(self.root / "old-folder")
                    self.folder.mkdir()
                else:
                    path.write_bytes(path.read_bytes() + b" ")
                return target

            with self.subTest(path=path.name), patch("os.readlink", side_effect=change):
                self.preview(2, selected=self.uid, incomplete=1)
