"""Synthetic Core mappings and header samples. No mount or media access."""

from unittest.mock import Mock, call, patch

from test_bridge import LocalBridgeTest

HASH = "12345678" + "0" * 24 + "abcdef01"
JOB = {"category": "sonarr-cloud", "hash": HASH}


def pack(count=1):
    return {
        "hash": HASH,
        "type": "tv",
        "files": [
            {
                "file_index": i + 1,
                "size": 32768,
                "season": 1,
                "episode": i + 1,
                "fuse_path": f"tv/Fixture (2020)/Season.01/Fixture_S01E{i + 1:02d}_{HASH[:8]}.mkv",
            }
            for i in range(count)
        ],
    }


class ReadinessChecks(LocalBridgeTest):
    def test_mapping_alone_never_reads_or_reports_a_sample(self):
        with patch("builtins.open") as opened, patch("os.open") as os_open:
            self.assertEqual(
                self.bridge.torrent_readiness(JOB, pack(13)), "mapped_unread"
            )
        opened.assert_not_called()
        os_open.assert_not_called()

    def test_readable_middle_cannot_rescue_one_bad_header_then_recovery(self):
        answer = pack(13)
        broken = {13}

        def read(index, size, offset, limit):
            if index in broken and offset == 0:
                raise OSError("private fixture path")
            return size, b"x" * limit

        self.assertEqual(read(13, 32768, 16384, 1), (32768, b"x"))
        reader = Mock(side_effect=read)
        check = self.bridge.torrent_readiness
        self.assertEqual(
            check(JOB, answer, read_header=reader), "inconclusive_unavailable"
        )
        self.assertEqual(
            reader.call_args_list, [call(i + 1, 32768, 0, 4096) for i in range(13)]
        )
        broken.clear()
        self.assertEqual(check(JOB, answer, read_header=reader), "sampled")
        self.assertEqual(reader.call_count, 26)
        self.bridge.log.assert_not_called()

    def test_combined_episode_alias_is_one_small_physical_file(self):
        answer = pack()
        answer["files"][0]["size"] = 17
        info = {b"name": b"Fixture.S01E01E02.mkv", b"length": 17}
        aliases = self.bridge.torrent_episode_aliases(info, answer["files"], HASH)
        reader = Mock(return_value=(17, b"x" * 17))
        self.assertEqual(
            self.bridge.torrent_readiness(JOB, answer, read_header=reader), "sampled"
        )
        reader.assert_called_once_with(1, 17, 0, 17)
        self.assertEqual(
            aliases, {"Fixture_S01E01_12345678.mkv": "Fixture_S01E01E02_12345678.mkv"}
        )
        self.assertEqual(
            answer["files"][0]["fuse_path"], pack()["files"][0]["fuse_path"]
        )

    def test_movie_uses_hash_tail_and_special_can_omit_season_zero(self):
        check = self.bridge.torrent_readiness
        movie = {"category": "radarr-cloud", "hash": HASH}
        entry = {"file_index": 1, "size": 100}
        answer = {"hash": HASH, "type": "movie", "files": [entry]}
        for name in ("Film_1080p", "Film_2020_2160p_DV_5.1_REMUX"):
            entry["fuse_path"] = f"movies/{name}_{HASH[-8:]}.mkv"
            self.assertEqual(check(movie, answer), "mapped_unread")
        for invalid in ([{**entry, "season": 1}], [entry, {**entry, "file_index": 2}]):
            self.assertEqual(
                check(movie, {**answer, "files": invalid}), "inconclusive_manifest"
            )
        for path in (
            "movies/Film_1080p_12345678.mkv",
            "movies/sub/Film_1080p_abcdef01.mkv",
        ):
            entry["fuse_path"] = path
            self.assertEqual(check(movie, answer), "inconclusive_manifest")
        special = pack()
        del special["files"][0]["season"]
        special["files"][0]["fuse_path"] = (
            "tv/Fixture/Season.00/Fixture_S00E01_12345678.mkv"
        )
        self.assertEqual(check(JOB, special), "mapped_unread")

    def test_require_full_identity_and_matching_category(self):
        for job, answer in (
            (JOB, None),
            (JOB, {**pack(), "hash": HASH[:8] + "1" * 32}),
            (JOB, {**pack(), "type": "movie"}),
            ({**JOB, "category": "sonarr-usenet"}, pack()),
            ({**JOB, "hash": "x" * 40}, {**pack(), "hash": "x" * 40}),
        ):
            with self.subTest(job=job, answer=answer):
                self.assertEqual(
                    self.bridge.torrent_readiness(job, answer), "inconclusive_identity"
                )

    def test_requested_season_and_single_episode_must_match(self):
        check = self.bridge.torrent_readiness
        self.assertEqual(check(JOB, pack(), season=1, episode=1), "mapped_unread")
        for decision in ("added", "already_present", "replaced"):
            self.assertEqual(
                check(JOB, {**pack(), "decision": decision}), "mapped_unread"
            )
        self.assertEqual(check(JOB, pack(), season=2), "inconclusive_manifest")
        self.assertEqual(
            check(JOB, pack(), season=1, episode=2), "inconclusive_manifest"
        )
        self.assertEqual(
            check(JOB, pack(2), season=1, episode=1), "inconclusive_manifest"
        )

    def test_validate_entire_manifest_before_first_read(self):
        check = self.bridge.torrent_readiness
        reader = Mock()
        first, second = pack(2)["files"]
        for changes in (
            {"files": []},
            {"files": [first, None]},
            {"files": [first, {"size": 1}]},
            {"dry_run": True},
            {"skipped": [{"season": 1, "episode": 3}]},
            {"decision": "kept"},
            {"decision": "unknown"},
        ):
            with self.subTest(changes=changes):
                self.assertEqual(
                    check(JOB, {**pack(), **changes}, read_header=reader),
                    "inconclusive_manifest",
                )
        for changes in (
            {"file_index": False},
            {"file_index": 1},
            {"file_index": 0},
            {"file_index": -1},
            {"size": True},
            {"size": 0},
            {"size": 1 << 63},
            {"episode": 3},
            {"season": 0},
            {"season": True},
            {**first, "file_index": 2},
            {"fuse_path": None},
            {"fuse_path": "/" + second["fuse_path"]},
            {"fuse_path": second["fuse_path"].replace("tv/", "tv/../")},
            {"fuse_path": second["fuse_path"].replace("tv/", "tv//")},
            {"fuse_path": second["fuse_path"].replace("Fixture", "Bad\\name")},
            {"fuse_path": second["fuse_path"].replace("Fixture", "Bad\x00name")},
            {"fuse_path": second["fuse_path"].replace("Fixture", "Other", 1)},
            {"fuse_path": second["fuse_path"].replace("Fixture", "Other")},
            {"fuse_path": second["fuse_path"].replace("Fixture", "x" * 256)},
            {"fuse_path": second["fuse_path"].replace("Season.01", "Season.02")},
            {"fuse_path": second["fuse_path"].replace(HASH[:8], HASH[-8:])},
        ):
            with self.subTest(changes=changes):
                answer = {**pack(), "files": [first, {**second, **changes}]}
                self.assertEqual(
                    check(JOB, answer, read_header=reader), "inconclusive_manifest"
                )
        reader.assert_not_called()

    def test_file_budget_is_all_or_nothing(self):
        check = self.bridge.torrent_readiness
        reader = Mock(return_value=(32768, b"x" * 4096))
        self.assertEqual(
            check(JOB, pack(129), read_header=reader), "inconclusive_limit"
        )
        reader.assert_not_called()
        self.assertEqual(check(JOB, pack(128), read_header=reader), "sampled")
        self.assertEqual(reader.call_count, 128)

    def test_private_errors_and_partial_samples_are_inconclusive(self):
        for sample, reason in (
            (TimeoutError("private path"), "timeout"),
            (RuntimeError("private title"), "unavailable"),
            (None, "unavailable"),
            ((123, b"x" * 4096), "size"),
            ((32768, b""), "empty"),
            ((32768, b"x" * 4095), "short"),
            ((32768, b"x" * 4097), "unavailable"),
            ((32768, "x" * 4096), "unavailable"),
        ):
            with self.subTest(reason=reason):
                reader = Mock(side_effect=[sample])
                result = self.bridge.torrent_readiness(JOB, pack(), read_header=reader)
                self.assertEqual(result, "inconclusive_" + reason)
        self.bridge.log.assert_not_called()
