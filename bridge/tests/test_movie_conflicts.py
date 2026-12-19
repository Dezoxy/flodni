"""Report-only Radarr movie checks with synthetic metainfo and grab history."""

import base64
from pathlib import Path
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_torrent_alias import encode

FILENAME = "Radarr movie warning: torrent video filename conflicts with requested title"
RELEASE = "Radarr movie warning: release title conflicts with requested title"
EXPECTED = "Copper.Meadow.2023.1080p"
DIFFERENT = "Winter.Lantern.2018.720p"


class MovieConflictChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.movie = {
            "title": "Copper Meadow",
            "originalTitle": "Silver Grove",
            "alternateTitles": [{"title": "Distant Forest"}],
            "year": 2023,
            "imdbId": "tt0000998",
        }

    def file(self, *, name=EXPECTED, filename=None, source=EXPECTED, magnet=False):
        bridge = self.bridge
        info = {b"name": name.encode(), b"private": 1}
        if filename is not None:
            info[b"files"] = [
                {b"path": [b"folder", filename.encode()], b"length": 1234},
                {b"path": [b"cover.jpg"], b"length": 123},
            ]
        else:
            info[b"length"] = 1234
        torrent = encode({b"info": info})
        info_hash = bridge.torrent_identity(torrent)[0]
        bridge.LINK_ROOT.mkdir()
        store = bridge.Store(self.root / "torrents.json")
        job = {
            "hash": info_hash,
            "name": name,
            "category": "radarr-cloud",
            "state": "metaDL",
        }
        with store.lock:
            store.persist(info_hash, job)
        records = [{"movieId": 4321, "sourceTitle": source}]
        events = []
        bridge.log.side_effect = events.append

        def add(url, payload, headers, timeout):
            events.append("Library add")
            return {"files": [{"fuse_path": "movies/Mounted.mkv", "size": 1234}]}

        link = f"magnet:?xt=urn:btih:{info_hash}&dn={name}"
        with (
            patch.object(
                bridge, "app_get", side_effect=[{"records": records}, self.movie]
            ) as get,
            patch.object(bridge, "request", side_effect=add) as request,
        ):
            bridge.file_torrent(
                store, job, None if magnet else torrent, link if magnet else None
            )
        self.assertEqual(get.call_count, 2)
        request.assert_called_once()
        self.assertEqual(
            request.call_args.args[0], bridge.FLODNI_URL + "/api/library/add"
        )
        payload = {
            "hash": info_hash,
            "magnet": link
            if magnet
            else bridge.own_trackers_magnet(info_hash, [], name),
            "metadata_wait": bridge.METADATA_WAIT,
            "release_title": name,
            "title": "Copper Meadow",
            "type": "movie",
            "year": 2023,
            "imdb": "tt0000998",
        }
        if not magnet:
            payload["torrent_file"] = base64.b64encode(torrent).decode()
        self.assertEqual(request.call_args.args[1], payload)
        row = store.get(info_hash)
        self.assertEqual(row["state"], "stoppedUP")
        staged = Path(row["content_path"]) / "Mounted.mkv"
        self.assertEqual(str(staged.readlink()), "/cloud/virtual/movies/Mounted.mkv")
        for raw in (
            "Silver Grove",
            "Distant Forest",
            "tt0000998",
            "sourceTitle",
            "movieId",
        ):
            self.assertNotIn(raw, store.path.read_text())
        self.assertEqual(events[-2:], ["Library add", "Torrent filed (1 files)"])
        return events[:-2]

    def test_video_warning_before_library_add_and_staging(self):
        self.assertEqual(self.file(filename=DIFFERENT + ".mkv"), [FILENAME])

    def test_torrent_release_warning_with_matching_video(self):
        self.assertEqual(
            self.file(name=DIFFERENT, filename=EXPECTED + ".mp4"), [RELEASE]
        )

    def test_grab_title_warning_even_for_magnet(self):
        self.assertEqual(self.file(source=DIFFERENT, magnet=True), [RELEASE])

    def test_single_file_does_not_duplicate_the_same_warning(self):
        self.assertEqual(self.file(name=DIFFERENT + ".mkv"), [FILENAME])

    def test_silent_filing_when_optional_alias_metadata_is_malformed(self):
        self.movie["alternateTitles"] = [None]
        self.assertEqual(self.file(name=DIFFERENT, source={"unknown": True}), [])

    def test_high_confidence_and_inconclusive_names(self):
        for candidate, warn in [
            (DIFFERENT, True),
            ("Winter Lantern (2023)", True),
            ("Winter-Lantern_2021.mkv", True),
            ("Copper Meadow (2005)", False),
            ("SILVER.GROVE.2018.WEB", False),
            ("Distant-Forest.2023.1080p", False),
            ("Copper.Meadows.1998.REPACK", False),
            ("Copper.Meadow.II.1998.Extended.Edition", False),
            ("Winter.Lantern.Part.2.2018", False),
            ("Winter.Lantern.2018.Sample.mkv", False),
            ("Winter.Lantern.2018.S01E02.mkv", False),
            ("Winter.Lantern.2018/opaque", False),
            ("Winter.Lantern.2018.720p.EXTRAS", False),
            ("Web.Download.2018", False),
            ("XYZ.ABC.2018", False),
            ("Winter.Lantern.III.2018", False),
            ("Director's.Cut.2018", False),
            ("Main.Feature.2018.mkv", False),
            ("Unknown.Movie.2018", False),
            ("Winter.Lantern.2018.2023.1080p", False),
            ("Winter.Lantern.1080p", False),
            ("Winter.2018.1080p", False),
            ("0123abc.942def.2018.mkv", False),
            ("[Site] Winter Lantern 2018", False),
            ("folder/Winter Lantern 2018", False),
            ("Winter Lantern\n2018", False),
            ("Some." * 5000 + "Lantern.2018", False),
            (None, False),
            (["Winter Lantern 2018"], False),
        ]:
            with self.subTest(candidate=str(candidate)[:60]):
                self.assertEqual(
                    self.bridge.movie_title_conflict(self.movie, candidate), warn
                )

    def test_requested_title_with_different_word_breaks_is_not_a_conflict(self):
        for title, candidate in [
            ("Sunflower Moonlight", "Sun-Flower.Moon-Light.2023.mkv"),
            ("Sun-Flower Moon-Light", "Sunflower.Moonlight.2023.1080p"),
        ]:
            with self.subTest(title=title):
                movie = {**self.movie, "title": title}
                self.assertFalse(self.bridge.movie_title_conflict(movie, candidate))

    def test_missing_fields_and_unknown_aliases(self):
        for movie, candidate, warn in [
            ({"title": "Copper Meadow", "year": 2023}, DIFFERENT, True),
            ({"title": "Copper Meadow", "year": 2018}, DIFFERENT, False),
            ({"title": "Copper Meadow", "year": 2019}, DIFFERENT, False),
            ({"title": "Copper Meadow", "year": 2020}, DIFFERENT, True),
            ({**self.movie, "originalTitle": "WinterLantern"}, DIFFERENT, False),
            ({**self.movie, "originalTitle": None}, "Winter Lantern 2023", False),
            ({**self.movie, "alternateTitles": None}, "Winter Lantern 2023", False),
            ({**self.movie, "year": None}, DIFFERENT, False),
            ({**self.movie, "title": "Copper"}, DIFFERENT, False),
            ({**self.movie, "title": "Copper Meadow II"}, DIFFERENT, False),
            ({**self.movie, "alternateTitles": [{}]}, DIFFERENT, False),
            ({**self.movie, "originalTitle": "Wíntér Lantern"}, DIFFERENT, False),
        ]:
            with self.subTest(movie=movie):
                self.assertEqual(
                    self.bridge.movie_title_conflict(movie, candidate), warn
                )

    def test_multiple_history_records_leave_the_existing_request_unchanged(self):
        bridge = self.bridge
        records = [{"movieId": 4321, "sourceTitle": DIFFERENT}, {"movieId": 4322}]
        with (
            patch.object(bridge, "grab_history", return_value=records),
            patch.object(bridge, "app_get", return_value=self.movie) as get,
        ):
            fields = bridge.library_request("radarr", "a" * 40, release_title=DIFFERENT)
        get.assert_called_once_with("radarr", "/movie/4321")
        self.assertEqual(
            fields,
            {
                "type": "movie",
                "title": "Copper Meadow",
                "year": 2023,
                "imdb": "tt0000998",
            },
        )
        bridge.log.assert_not_called()

    def test_no_guessing_from_ambiguous_manifests(self):
        video = {b"path": [(DIFFERENT + ".mkv").encode()], b"length": 100}
        for info in [
            None,
            {b"files": [video, video]},
            {b"files": [video], b"file tree": {}},
            {b"files": [video], b"length": 22},
            {b"files": [video, {b"path": [b"\xff"], b"length": 10}]},
            {b"files": [{**video, b"path.utf-8": [b"other"]}]},
            {b"files": [None]},
            {b"files": [{**video, b"length": 0}]},
        ]:
            with self.subTest(info=info):
                self.assertIsNone(self.bridge.torrent_movie_filename(info))
