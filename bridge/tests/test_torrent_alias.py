"""Pin Sonarr's staged episode names to the uploaded metainfo and daemon response."""

from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from test_bridge import LocalBridgeTest


def encode(value):
    if isinstance(value, bytes):
        return str(len(value)).encode() + b":" + value
    if isinstance(value, int):
        return f"i{value}e".encode()
    if isinstance(value, list):
        return b"l" + b"".join(encode(item) for item in value) + b"e"
    return (
        b"d" + b"".join(encode(k) + encode(v) for k, v in sorted(value.items())) + b"e"
    )


class TorrentAliasChecks(LocalBridgeTest):
    category = "sonarr-cloud"
    pair = b"Untrusted.Original.S01E01E02.mkv"
    third = b"Untrusted.Original.S01E03.mkv"

    def setUp(self):
        super().setUp()
        self.bridge.LINK_ROOT.mkdir()
        self.store = self.bridge.Store(self.root / "torrents.json")
        self.handler = SimpleNamespace(store=self.store, reply=lambda body: body)

    def complete(
        self,
        source,
        episodes=((1, 120),),
        *,
        category=None,
        response_update=None,
        mutate_files=None,
        magnet=False,
        expected="stoppedUP",
    ):
        bridge = self.bridge
        category = category or self.category
        layout = source if isinstance(source, dict) else {b"files": source}
        torrent = encode(
            {b"info": {b"name": b"Fixture season", b"private": 1, **layout}}
        )
        info_hash = bridge.torrent_identity(torrent)[0]
        files = [
            {
                "fuse_path": f"tv/Fixture/Season.01/Fixture_S01E{number:02d}_{info_hash[:8]}.mkv",
                "size": size,
                "season": 1,
                "episode": number,
                "file_index": index,
                "path": f"/stubs/not-the-original-{index}.stub",
            }
            for index, (number, size) in enumerate(episodes, 1)
        ]
        if response_update:
            files[0].update(response_update)
        if mutate_files:
            mutate_files(files)
        job = self.pending_job(self.store, info_hash, "Fixture season", category)
        with (
            patch.object(
                bridge, "library_request", return_value={"type": "tv", "season": 1}
            ),
            patch.object(bridge, "request", return_value={"files": files}) as request,
        ):
            bridge.file_torrent(
                self.store,
                job,
                None if magnet else torrent,
                f"magnet:?xt=urn:btih:{info_hash}",
            )
        request.assert_called_once()
        row = self.store.get(info_hash)
        self.assertEqual(row["state"], expected)
        return row, files

    @staticmethod
    def source(name, size):
        return {b"length": size, b"path": [b"subfolder", name]}

    def qbit_files(self, row):
        return self.bridge.Bridge.api(
            self.handler, "torrents/files", {"hash": row["hash"]}, []
        )

    def assert_uses_original_names(self, row, files):
        folder = Path(row["content_path"])
        self.assertEqual(
            {child.name: str(child.readlink()) for child in folder.iterdir()},
            {
                Path(entry["fuse_path"]).name: f"/cloud/virtual/{entry['fuse_path']}"
                for entry in files
            },
        )

    def test_pair_alias_preserves_qbit_listing_fuse_target_and_cleanup_after_restart(
        self,
    ):
        source = [self.source(self.third, 120), self.source(self.pair, 120)]
        row, files = self.complete(source, episodes=((1, 120), (3, 120)))
        target = files[0]["fuse_path"]
        original = Path(target).name
        alias = original.replace("_S01E01_", "_S01E01E02_")
        folder = Path(row["content_path"])

        self.assertEqual(str((folder / alias).readlink()), f"/cloud/virtual/{target}")
        self.assertFalse((folder / original).is_symlink())
        self.assertEqual(
            [(entry["name"], entry["size"]) for entry in self.qbit_files(row)],
            [(alias, 120), (Path(files[1]["fuse_path"]).name, 120)],
        )
        self.assertEqual(set(row["files"][0]), {"name", "size"})
        self.store = self.bridge.Store(self.store.path)
        self.store.remove(row["hash"], delete_files=True)
        self.assertFalse(folder.exists())

    def test_size_disambiguates_two_sources_with_the_same_first_episode(self):
        source = [
            self.source(b"Other.S01E01E02E03.mkv", 121),
            self.source(self.pair, 120),
        ]
        row, files = self.complete(source)
        alias = Path(files[0]["fuse_path"]).name.replace("_S01E01_", "_S01E01E02_")
        self.assertTrue((Path(row["content_path"]) / alias).is_symlink())

    def test_single_file_metainfo_can_supply_episode_suffixes(self):
        source = {b"name": b"Fixture.S01E01E02E03.mkv", b"length": 120}
        row, files = self.complete(source)
        alias = Path(files[0]["fuse_path"]).name.replace("_S01E01_", "_S01E01E02E03_")
        self.assertTrue((Path(row["content_path"]) / alias).is_symlink())

    def test_ambiguity_or_untrusted_input_keeps_the_daemon_basename(self):
        options = (
            ([self.source(self.pair, 119)], {}),
            (
                [
                    self.source(self.pair, 120),
                    self.source(b"Duplicate.S01E01.mkv", 120),
                ],
                {},
            ),
            ([self.source(self.pair, 120), self.source(b"Unnumbered.mkv", 120)], {}),
            ([self.source(b"Bad.S01E01E02.S02E01.mkv", 120)], {}),
            ([self.source(b"Bad.S01E01E03.mkv", 120)], {}),
            ([self.source(b"Bad.S01E01E02-E03.mkv", 120)], {}),
            ([self.source(b"Bad.S01E01E02.E03.mkv", 120)], {}),
            ([self.source(b"bad\\name.S01E01E02.mkv", 120)], {}),
            ([{**self.source(self.pair, 120), b"path.utf-8": [self.third]}], {}),
            (b"malformed", {}),
            ([self.source(self.pair, 120)], {"response_update": {"season": 2}}),
            ([self.source(self.pair, 120)], {"response_update": {"episode": 0}}),
            ([self.source(self.pair, 120)], {"response_update": {"size": "120"}}),
            (
                [self.source(self.pair, 120)],
                {
                    "response_update": {
                        "fuse_path": "tv/Fixture/Fixture_S01E01_deadbeef.mkv"
                    }
                },
            ),
            ([self.source(self.pair, 120)], {"magnet": True}),
            ([self.source(self.pair, 120)], {"category": "radarr-cloud"}),
        )
        for source, kwargs in options:
            with self.subTest(source=source, kwargs=kwargs):
                row, files = self.complete(source, **kwargs)
                self.assert_uses_original_names(row, files)
                self.store.remove(row["hash"], delete_files=True)

    def test_alias_does_not_claim_an_episode_already_returned_as_another_file(self):
        source = [self.source(self.pair, 120), self.source(b"Fixture.S01E02.mkv", 125)]
        row, files = self.complete(source, episodes=((1, 120), (2, 125)))
        self.assert_uses_original_names(row, files)

    def test_loose_daemon_markers_cannot_swap_equal_sized_files(self):
        for earlier in (b"Show.S01.E01.", b"ShowS01E01."):
            with self.subTest(earlier=earlier):
                competitor = earlier.replace(b"E01.", b"E03.")
                source = [
                    self.source(earlier + b"S01E03.mkv", 120),
                    self.source(competitor + b"S01E01E02.mkv", 120),
                ]
                row, files = self.complete(source, episodes=((1, 120), (3, 120)))
                self.assert_uses_original_names(row, files)
                self.store.remove(row["hash"], delete_files=True)

    def test_daemon_directory_fallback_keeps_the_match_ambiguous(self):
        for basename in (b"video.mkv", b".mkv"):
            with self.subTest(basename=basename):
                source = [
                    self.source(self.pair, 120),
                    {b"length": 120, b"path": [b"Other.S01.E01", basename]},
                ]
                row, files = self.complete(source)
                self.assert_uses_original_names(row, files)
                self.store.remove(row["hash"], delete_files=True)

    def test_alias_does_not_replace_an_existing_basename(self):
        def colliding_file(files):
            files[1]["fuse_path"] = files[0]["fuse_path"].replace(
                "_S01E01_", "_S01E01E02_"
            )

        source = [self.source(self.pair, 120), self.source(self.third, 125)]
        row, files = self.complete(
            source, episodes=((1, 120), (3, 125)), mutate_files=colliding_file
        )
        self.assert_uses_original_names(row, files)

    def test_failed_journal_save_rolls_back_the_alias_symlink(self):
        save = self.store.save
        staging = self.bridge.LINK_ROOT / self.category

        def fail_completion():
            row = next(iter(self.store.torrents.values()))
            if row["state"] == "stoppedUP":
                (link,) = Path(row["content_path"]).iterdir()
                self.assertIn("_S01E01E02_", link.name)
                self.assertTrue(link.is_symlink())
                raise OSError
            save()

        with patch.object(self.store, "save", side_effect=fail_completion):
            self.complete([self.source(self.pair, 120)], expected="error")
        self.assertEqual(list(staging.iterdir()), [])

    def test_cleanup_refuses_unrelated_targets_and_preserves_legacy_rows(self):
        row, files = self.complete([self.source(self.pair, 120)])
        folder = Path(row["content_path"])
        alias = row["files"][0]["name"]
        link = folder / alias
        link.unlink()
        wrong = f"/cloud/virtual/{files[0]['fuse_path']}".replace(
            "_S01E01_", "_S01E03_"
        )
        link.symlink_to(wrong)
        self.store.remove(row["hash"], delete_files=True)
        self.assertEqual(str(link.readlink()), wrong)

        row, files = self.complete([self.source(self.pair, 120)], magnet=True)
        self.assert_uses_original_names(row, files)
        self.store.remove(row["hash"], delete_files=True)
        self.assertFalse(Path(row["content_path"]).exists())
