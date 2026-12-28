"""Distinct raw uploads resolving to a common saved Core manifest."""

import io
import json
import os
import threading
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import patch

from test_bridge import LocalBridgeTest

MOVIES = "radarr-usenet"
TV = "sonarr-usenet"
RELEASE = "b" * 64
FILES = {"First.mkv": 10, "Second.mp4": 20}


def counts(jobs=0, verified=0, groups=0, *, repeated=0, extra=0, same=0, shared=0):
    return {
        "jobs": jobs,
        "verified_jobs": verified,
        "unknown_jobs": jobs - verified,
        "manifest_groups": groups,
        "repeated_groups": repeated,
        "extra_distinct_uploads": extra,
        "same_digest_jobs": same,
        "shared_groups": shared,
    }


class NZBRepeats(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.b = self.bridge
        self.b.STATE_DIR = self.root.resolve()
        self.journal = self.b.STATE_DIR / "usenet.json"
        self.companion = self.b.STATE_DIR / self.b.MANIFEST_FILE
        self.jobs, self.records = {}, {}

    def add(
        self,
        digest,
        *,
        category=TV,
        release=RELEASE,
        files=None,
        status="Completed",
        reason="",
    ):
        files = FILES if files is None else files
        uid = f"{len(self.jobs) + 1:012x}" + "a" * 20
        self.jobs[uid] = job = {
            "category": category,
            "nzo_id": uid,
            "digest": digest * 64,
            "name": "Private " + str(len(self.jobs)),
            "status": status,
            "bytes": sum(files.values()) if status == "Completed" else 0,
            "fail_message": reason,
        }
        if release:
            selection = {"id": release, "files": files}
            self.records[uid] = selection | {
                "attempt": self.b.attempt_fingerprint(job, selection)
            }
        return uid

    def save(self):
        self.journal.write_text(json.dumps(self.jobs))
        self.companion.write_text(json.dumps({"version": 1, "jobs": self.records}))
        self.companion.chmod(0o600)

    def report(self, *, status="ok", tv=None, movies=None):
        out, err = io.StringIO(), io.StringIO()
        with (
            patch("socket.socket", side_effect=AssertionError("network")),
            patch.object(
                self.b, "flodni_auth", side_effect=AssertionError("credential")
            ),
            patch.object(
                self.b, "usenet_key", side_effect=AssertionError("credential")
            ),
            patch.object(self.b, "Store", side_effect=AssertionError("recovery")),
            patch.object(
                self.b.Usenet, "from_env", side_effect=AssertionError("recovery")
            ),
            redirect_stdout(out),
            redirect_stderr(err),
            self.assertRaises(SystemExit) as result,
        ):
            self.b.main(["--nzb-repeats"])
        self.assertEqual(result.exception.code, 0 if status == "ok" else 2)
        self.assertEqual(err.getvalue(), "")
        self.b.log.assert_not_called()
        categories = (
            {}
            if status == "incomplete"
            else {TV: tv or counts(), MOVIES: movies or counts()}
        )
        self.assertEqual(
            json.loads(out.getvalue()),
            {"version": 1, "status": status, "categories": categories},
        )

    def test_multiple_groups_distinct_digests_and_cross_category_reuse(self):
        self.add("1")
        self.add("2", files=dict(reversed(FILES.items())))
        self.add("3")
        self.add("1")
        self.add("4", release="d" * 64)
        self.add("5", release="d" * 64)
        self.add("1", category=MOVIES)
        self.add("7", category=MOVIES, release="e" * 64)
        self.save()
        self.report(
            tv=counts(6, 6, 2, repeated=2, extra=3, same=1, shared=1),
            movies=counts(2, 2, 2, shared=1),
        )

    def test_old_jobs_partial_coverage_and_same_raw_retry(self):
        self.add("1", status="Failed", reason=self.b.USENET_REJECTED, release=None)
        self.add("1")
        self.add("2", release=None)
        self.add("3", status="Queued")
        self.add("4", status="Paused", reason=self.b.USENET_INTERRUPTED)
        self.add("5", status="Paused", reason=self.b.USENET_TEMPORARY, release=None)
        self.save()
        self.report(status="partial", tv=counts(6, 3, 1, repeated=1, extra=2, same=1))
        self.companion.rename(self.root / "offline")
        self.report(status="partial", tv=counts(6, same=1))

    def test_status_contradictions_and_failed_attempts_are_unverified(self):
        self.add("1", status="Failed", reason=self.b.USENET_REJECTED)
        self.add("2", reason=self.b.USENET_INTERRUPTED)
        self.add("3", status="Queued", reason=self.b.USENET_REJECTED)
        self.add("4", status="Paused", reason=self.b.USENET_REJECTED)
        self.add("5")
        self.jobs[self.add("6", status="Queued")]["bytes"] = 1
        self.save()
        self.report(status="partial", tv=counts(6, 1, 1))

    def test_conflicting_release_evidence_is_not_a_repeat(self):
        self.add("1")
        self.add("2")
        self.add("3", category=MOVIES, files={"First.mkv": 11, "Second.mp4": 19})
        self.add("4", release="d" * 64)
        self.save()
        self.report(status="partial", tv=counts(3, 1, 1), movies=counts(1))

    def test_file_bounds_precede_unicode_normalization(self):
        self.add("1", files={"a" * 256 + ".mkv": 100})
        self.save()
        with patch.object(
            self.b, "check_unambiguous", side_effect=AssertionError("unbounded input")
        ):
            self.report(status="partial", tv=counts(1))

    def test_missing_unsafe_or_noncanonical_roots(self):
        for root in (Path("/"), Path("/proc"), Path("."), self.b.STATE_DIR / ".."):
            with patch.object(self.b, "STATE_DIR", root):
                self.report(status="incomplete")

    def test_strict_journals_and_optional_evidence(self):
        self.report(status="incomplete")
        self.save()
        self.report()
        uid = self.add("1")
        self.add("2")
        self.save()
        journal, evidence = self.journal.read_text(), self.companion.read_text()
        for bad in (
            "{}",
            evidence.replace("First.mkv", "../bad.mkv"),
            evidence.replace('"jobs":', '"jobs": {}, "jobs":'),
            evidence.replace(RELEASE, "a" * 64),
        ):
            self.companion.write_text(bad)
            self.report(status="partial", tv=counts(2))
        self.save()
        self.companion.chmod(0o644)
        self.report(status="partial", tv=counts(2))
        self.companion.chmod(0o600)
        self.jobs[uid]["digest"] = "9" * 64
        self.save()
        self.report(status="partial", tv=counts(2))
        for bad in (
            "{",
            journal.replace('"name":', '"name": "Private", "name":'),
            journal.replace(TV, "other"),
        ):
            self.journal.write_text(bad)
            self.report(status="incomplete")

    def test_unsafe_inputs_and_size_limits(self):
        self.add("1")
        self.add("2")
        self.save()
        for limit in ("MANIFEST_BYTES", "MANIFEST_JOBS"):
            with patch.object(self.b, limit, 1):
                self.report(status="partial", tv=counts(2))
        with patch.object(self.b, "AUDIT_MAX_BYTES", 1):
            self.report(status="incomplete")
        saved = self.root / "saved"
        self.companion.rename(saved)
        self.companion.symlink_to(saved)
        self.report(status="partial", tv=counts(2))
        aliased = self.root / "aliased"
        aliased.symlink_to(self.root.resolve(), target_is_directory=True)
        with patch.object(self.b, "STATE_DIR", aliased):
            self.report(status="incomplete")
        os.link(self.journal, self.root / "other")
        self.report(status="incomplete")

    def test_racing_edit_discards_every_count(self):
        self.add("1")
        self.add("2")
        self.save()
        read = self.b.read_manifests
        for path in (self.journal, self.companion):

            def race(*args, path=path):
                result = read(*args)
                path.write_bytes(path.read_bytes() + b" ")
                return result

            with patch.object(self.b, "read_manifests", side_effect=race):
                self.report(status="incomplete")

    def test_read_only_no_staging_or_credentials(self):
        self.add("1")
        self.add("2")
        self.save()
        original = os.open

        def guarded(name, flags, *, dir_fd=None):
            self.assertTrue(flags & os.O_NOFOLLOW)
            self.assertFalse(
                flags & (os.O_CREAT | os.O_WRONLY | os.O_RDWR | os.O_TRUNC)
            )
            self.assertIn(
                name, (*self.b.STATE_DIR.parts, "usenet.json", self.b.MANIFEST_FILE)
            )
            return original(name, flags, dir_fd=dir_fd)

        def snapshot():
            return {
                p.name: (p.stat().st_ino, p.stat().st_ctime_ns, p.read_bytes())
                for p in self.root.iterdir()
            }

        before = snapshot()
        with (
            patch("os.open", side_effect=guarded),
            patch.object(Path, "open", side_effect=AssertionError("unscoped read")),
            patch("os.scandir", side_effect=AssertionError("staging")),
        ):
            self.report(tv=counts(2, 2, 1, repeated=1, extra=1))
        self.assertEqual(snapshot(), before)

    def test_replay_restart_held_job_and_removal(self):
        b = self.b
        (b.LINK_ROOT / TV).mkdir(parents=True)
        news = b.Usenet("synthetic")
        answer = {
            "id": RELEASE,
            "files": [
                {"path": f"usenet/{RELEASE}/{name}", "size": size}
                for name, size in FILES.items()
            ],
        }
        with (
            patch.object(threading.Thread, "start"),
            patch.object(b, "submit_nzb", return_value=answer) as submit,
        ):
            failed = news.add(TV, "First.nzb", b"first")
            with patch.object(
                b, "submit_nzb", side_effect=b.UnsupportedNZB("rejected")
            ):
                news.file(failed, b"first")
            uid = news.add(TV, "Synthetic.nzb", b"first")
            self.assertNotEqual(uid, failed)
            news.file(uid, b"first")
            self.report(status="partial", tv=counts(2, 1, 1, same=1))
            news.remove({"value": failed})
            self.assertEqual(news.add(TV, "Replay.nzb", b"first"), uid)
            self.report(tv=counts(1, 1, 1))
            held = news.add(TV, "Other.nzb", b"second")
            with (
                patch.object(b, "job_links", side_effect=SystemExit),
                self.assertRaises(SystemExit),
            ):
                news.file(held, b"second")
            self.report(tv=counts(2, 2, 1, repeated=1, extra=1))
            news = b.Usenet("synthetic")
            self.report(tv=counts(2, 2, 1, repeated=1, extra=1))
            self.assertEqual(news.jobs[held]["status"], "Paused")
            self.assertEqual(submit.call_count, 2)
            before = self.companion.read_bytes()
            news.remove({"value": uid})
            self.report(tv=counts(1, 1, 1))
            self.companion.write_bytes(before)
            self.report(tv=counts(1, 1, 1))
