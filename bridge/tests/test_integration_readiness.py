"""Offline checks for enforced imports in the pinned application harness."""

import hashlib
import json
import runpy
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from bridge.integration import run, upstream


class ReadinessQualification(unittest.TestCase):
    def setUp(self):
        work = self.enterContext(tempfile.TemporaryDirectory())
        self.harness = run.Harness(Path(work), None, enforce=True)
        self.video = Path(work) / "fixture.mkv"
        with self.video.open("wb") as file:
            file.truncate(24 << 20)
        self.enterContext(patch.object(self.harness, "video", return_value=self.video))

    def stage(self, app):
        names = (
            ["Example.S01E01E02.mkv", "Example.S01E03.mkv"]
            if app == "sonarr"
            else ["Synthetic.Film.2020.720p.mkv"]
        )
        return self.harness.stage_release(
            "example",
            app,
            "torrent",
            "Example",
            names,
            "white",
            episodes=(1, 3) if app == "sonarr" else (),
        )

    def test_only_exact_manifest_members_can_recover(self):
        for app in ("sonarr", "radarr"):
            fixture = self.stage(app)
            digest = hashlib.sha1(upstream.torrent_info(fixture)).hexdigest()
            answer = upstream.torrent_answer(fixture)
            self.assertEqual(answer["hash"], digest)
            self.assertEqual(answer["type"], "tv" if app == "sonarr" else "movie")
            self.assertEqual(answer["decision"], "added")
            self.assertFalse(answer["already_present"])
            files = answer["files"]
            if app == "sonarr":
                self.assertEqual([f["episode"] for f in files], [1, 3])
                self.assertTrue(
                    files[0]["fuse_path"].endswith(f"_S01E01_{digest[:8]}.mkv")
                )
            else:
                self.assertEqual(
                    files[0]["fuse_path"],
                    f"movies/Synthetic_Film_2020_1080p_{digest[-8:]}.mkv",
                )
            for index, file in enumerate(files, 1):
                target = {
                    "hash": digest,
                    "file_index": index,
                    "size": 24 << 20,
                    "fuse_path": file["fuse_path"],
                }
                self.assertEqual(
                    upstream.readiness_outcome(fixture, target),
                    "unavailable" if index == len(files) else "sampled",
                )
                recovered = fixture | {"hold": False}
                self.assertEqual(
                    upstream.readiness_outcome(recovered, target), "sampled"
                )
                for wrong in (
                    {"hash": "0" * 40},
                    {"file_index": 0},
                    {"size": 1},
                    {"offset": 1},
                    {"fuse_path": "other.mkv"},
                ):
                    self.assertEqual(
                        upstream.readiness_outcome(recovered, target | wrong),
                        "mismatch",
                    )

    def test_queue_must_retain_one_grab_without_failed_or_imported_rows(self):
        app = Mock(name="app")
        app.name = "sonarr"
        fixture = self.stage("sonarr")
        digest = hashlib.sha1(upstream.torrent_info(fixture)).hexdigest()
        rows = [
            {"downloadId": digest.upper(), "eventType": "grabbed", "episodeId": i}
            for i in (1, 2, 3)
        ]
        size = sum(length for _, length in fixture["files"])
        queue = [
            {
                "downloadId": digest.upper(),
                "status": "queued",
                "trackedDownloadState": "downloading",
                "size": size,
                "sizeleft": size,
            }
        ] * 3
        app.history_rows.return_value = rows
        app.api.return_value = {"records": queue}
        self.assertTrue(self.harness.queued(app, fixture, digest, 3))
        app.api.return_value = {"records": []}
        self.assertFalse(self.harness.queued(app, fixture, digest, 3))
        app.api.return_value = {"records": queue[:-1]}
        self.assertFalse(self.harness.queued(app, fixture, digest, 3))
        for change in (
            {"sizeleft": 0},
            {"sizeleft": size - 1},
            {"size": size - 1},
            {"size": size // 2, "sizeleft": size // 2},
            {"status": "downloading"},
            {"status": "paused"},
        ):
            with self.subTest(change=change):
                app.api.return_value = {"records": [*queue[:-1], queue[-1] | change]}
                self.assertFalse(self.harness.queued(app, fixture, digest, 3))
        for change in (
            {"status": "completed"},
            {"trackedDownloadState": "importPending"},
            {"status": "failed"},
        ):
            app.api.return_value = {"records": [queue[0] | change]}
            with self.assertRaises(RuntimeError):
                self.harness.queued(app, fixture, digest, 3)
        app.api.return_value = {"records": queue}
        for event in ("downloadFailed", "downloadFolderImported", "grabbed"):
            app.history_rows.return_value = [*rows, rows[0] | {"eventType": event}]
            with self.assertRaises(RuntimeError):
                self.harness.queued(app, fixture, digest, 3)

    def test_stale_movie_zero_remaining_requires_another_confirmed_refresh(self):
        app = Mock()
        app.name = "radarr"
        fixture = self.stage("radarr")
        digest = hashlib.sha1(upstream.torrent_info(fixture)).hexdigest()
        size = fixture["files"][0][1]
        row = {
            "downloadId": digest.upper(),
            "status": "queued",
            "trackedDownloadState": "downloading",
            "size": size,
            "sizeleft": size,
        }
        app.history_rows.return_value = [{"downloadId": digest, "eventType": "grabbed"}]
        app.api.side_effect = [
            {"records": [row | {"sizeleft": 0}]},
            {"records": [row]},
        ]
        with (
            patch.object(
                run, "docker", return_value=Mock(stdout="radarr header 1 unavailable")
            ),
            patch.object(self.harness, "release") as release,
            patch.object(self.harness, "check_blocklist"),
            patch.object(run.time, "sleep"),
        ):
            self.harness.verify_hold(app, fixture, 1, {})
            self.assertEqual(app.refresh_downloads.call_count, 2)
            self.assertTrue(
                all(
                    c.kwargs == {"confirm": True}
                    for c in app.refresh_downloads.call_args_list
                )
            )
            release.assert_called_once_with(fixture | {"hold": False})

    def test_requires_fresh_ordered_samples_after_last_unavailable(self):
        first = "sonarr header 1 sampled"
        second = "sonarr header 2 sampled"
        failure = "sonarr header 2 unavailable"
        for lines in (
            [first, failure, second],
            [first, failure, first, failure, second],
            [failure, second, first],
            [failure, first, "radarr header 2 sampled"],
            [first, second],
        ):
            with self.subTest(lines=lines):
                self.assertFalse(run.fresh_header_samples(lines, "sonarr", 2))
        self.assertTrue(
            run.fresh_header_samples(
                [
                    first,
                    failure,
                    first,
                    failure,
                    first,
                    "radarr header 1 unavailable",
                    second,
                ],
                "sonarr",
                2,
            )
        )
        self.assertTrue(
            run.fresh_header_samples(
                ["radarr header 1 unavailable", "radarr header 1 sampled"], "radarr", 1
            )
        )

    def test_held_job_sizes_match_the_known_physical_files(self):
        script = run.BRIDGE / "integration" / "filing_load.py"
        job = {
            "hash": "1" * 40,
            "state": "checkingDL",
            "progress": 0,
            "size": 1234,
            "total_size": 1234,
            "completion_on": -1,
            "content_path": "",
            "save_path": "",
        }

        def check(row, expected):
            response = Mock(status=200)
            response.getheader.return_value = "SID=fixture"
            response.read.side_effect = [b"Ok.", json.dumps([row]).encode(), b"[]"]
            with (
                patch("http.client.HTTPConnection") as client,
                patch.object(Path, "read_text", return_value="fixture"),
                patch("sys.argv", [str(script), "held", job["hash"], str(expected)]),
            ):
                client.return_value.getresponse.return_value = response
                runpy.run_path(str(script))

        with self.assertRaises(SystemExit) as stopped:
            check(job, 1234)
        self.assertEqual(stopped.exception.code, 0)
        for update, expected in (
            ({"size": 0}, 1234),
            ({"total_size": 0}, 1234),
            ({"size": 0, "total_size": 0}, 0),
            ({}, 2468),
        ):
            with (
                self.subTest(update=update, expected=expected),
                self.assertRaises(RuntimeError),
            ):
                check(job | update, expected)

    def test_existing_mode_keeps_the_legacy_fixture(self):
        self.harness.enforce = False
        for app in ("sonarr", "radarr"):
            release = self.stage(app)
            self.assertNotIn("hold", release)
            self.assertEqual(list(upstream.torrent_answer(release)), ["files"])

    def test_failed_or_changed_library_never_releases_the_hold(self):
        app = Mock()
        app.name = "radarr"
        fixture = self.stage("radarr")
        with (
            patch.object(
                run, "docker", return_value=Mock(stdout="radarr header 1 unavailable")
            ),
            patch.object(self.harness, "queued", return_value=True),
            patch.object(self.harness, "release") as release,
            patch.object(self.harness, "check_blocklist"),
            patch.object(self.harness, "library_files", return_value=set()),
        ):
            with self.assertRaises(RuntimeError):
                self.harness.verify_hold(app, fixture, 1, {"previous": "link"})
            stage = self.harness.staging / "radarr-cloud"
            stage.mkdir()
            (stage / "premature").mkdir()
            with self.assertRaises(RuntimeError):
                self.harness.verify_hold(app, fixture, 1, {})
            release.assert_not_called()
