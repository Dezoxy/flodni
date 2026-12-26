"""Sonarr torrent filing from synthetic grab history and episode metadata."""

import io
import json
from email.message import Message
from unittest.mock import patch

from test_bridge import LocalBridgeTest
from test_client_history import GRAB, START, TORRENT, page, row


def grab(uid, episode=1, second=5, **overrides):
    return (
        row(uid, GRAB, episode, second, downloadId=TORRENT.upper(), seriesId=7)
        | overrides
    )


class SonarrGrabChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        b = self.bridge
        b.LINK_ROOT.mkdir()
        self.store = b.Store(self.root / "torrents.json")
        self.series = {"id": 7, "title": "Synthetic", "firstAired": "2020-03-04"}
        self.episodes = {
            i: {"id": i, "seriesId": 7, "seasonNumber": 1, "episodeNumber": i}
            for i in (1, 2, 3)
        }

    def file(self, *pages, added=4):
        b = self.bridge
        self.store.remove(TORRENT, delete_files=True)
        replies = iter(pages)

        def lookup(_app, path, **_kwargs):
            if path.startswith("/history?"):
                response = next(replies, pages[-1])
                if isinstance(response, Exception):
                    raise response
                return response
            if path.startswith("/series/"):
                return self.series
            return self.episodes[int(path.split("/")[-1])]

        with (
            patch.object(b.threading.Thread, "start"),
            patch.object(b.time, "sleep"),
            patch.object(b.time, "time", return_value=START + added),
        ):
            magnet = "magnet:?xt=urn:btih:" + TORRENT
            self.assertTrue(
                self.store.claim([(TORRENT, "Release", None, magnet)], "sonarr-cloud")
            )
        with (
            patch.object(b, "app_get", side_effect=lookup) as get,
            patch.object(b.time, "sleep"),
            patch.object(b.time, "monotonic", side_effect=range(200)),
            patch.object(b.time, "time", return_value=START + 10),
            patch.object(
                b, "request", return_value={"files": [{"fuse_path": "tv/Episode.mkv"}]}
            ) as request,
        ):
            self.store.drain()
        return request, [call.args[1] for call in get.call_args_list]

    def test_only_new_sonarr_claims_delay_acknowledgement_outside_the_lock(self):
        b = self.bridge
        batch = [(TORRENT, "Release", None, None)]
        other = [("a" * 40, "Other", None, None)]

        def wait(_):
            self.assertFalse(self.store.lock.locked())

        with (
            patch.object(b.threading.Thread, "start"),
            patch.object(b.time, "time", return_value=START + 0.25),
            patch.object(b.time, "sleep", side_effect=wait) as sleep,
        ):
            self.assertTrue(self.store.claim(batch, "sonarr-cloud"))
            sleep.assert_called_once_with(0.75)
            sleep.reset_mock()
            self.assertTrue(self.store.claim(batch, "sonarr-cloud"))
            with patch.object(b, "FILING_CAPACITY", 1):
                self.assertFalse(self.store.claim(other, "sonarr-cloud"))
            self.assertTrue(self.store.claim(other, "radarr-cloud"))
            sleep.assert_not_called()

    def test_removed_hash_regrab_waits_for_current_episode_and_deduplicates(self):
        old = grab(10, 2, second=4)
        first, _ = self.file(page(old), added=1)
        self.assertEqual(first.call_args.args[1]["episode"], 2)
        current = grab(11)
        request, paths = self.file(
            page(old), page(old, current), page(grab(12), old, current)
        )
        request.assert_called_once()
        fields = request.call_args.args[1]
        self.assertEqual(fields["episode"], 1)
        self.assertEqual(fields["release_title"], "Release")
        self.assertEqual(fields["first_air_date"], "2020-03-04")
        self.assertEqual(paths[3:], ["/series/7", "/episode/1"])
        self.assertEqual(self.store.get(TORRENT)["state"], "stoppedUP")

    def test_distinct_episode_ids_with_the_same_number_stay_one_episode(self):
        self.episodes[2]["episodeNumber"] = 1
        request, _ = self.file(page(grab(10), grab(11, 2)))
        request.assert_called_once()
        self.assertEqual(request.call_args.args[1]["episode"], 1)

    def test_out_of_order_pack_after_an_earlier_attempt(self):
        old = grab(10, 3, second=1, seriesId=9)
        current = grab(11)
        request, paths = self.file(
            page(old, current), page(grab(12, 2), old, current, dict(current))
        )
        request.assert_called_once()
        fields = request.call_args.args[1]
        self.assertNotIn("episode", fields)
        self.assertEqual(fields["season"], 1)
        self.assertCountEqual(paths[2:], ["/series/7", "/episode/1", "/episode/2"])

    def test_explicit_pack_can_cross_a_clock_boundary_in_history_id_order(self):
        for kind in ("SeasonPack", "MultiEpisode"):
            with self.subTest(kind=kind):
                data = {"releaseType": kind}
                request, _ = self.file(
                    page(grab(11, 2, second=6, data=data), grab(10, data=data))
                )
                request.assert_called_once()
                self.assertNotIn("episode", request.call_args.args[1])

    def test_stale_history_alone_expires_without_filing(self):
        with patch.object(self.bridge, "HISTORY_WAIT", -1):
            request, paths = self.file(page(grab(1, second=3)))
        self.assertEqual(len(paths), 1)
        request.assert_not_called()
        self.assertEqual(self.store.get(TORRENT)["message"], "grab history unavailable")

    def test_partial_or_competing_history_never_reaches_core(self):
        current = grab(10)
        other = grab(11, 2)
        single = {"data": {"releaseType": "SingleEpisode"}}
        pack = {"data": {"releaseType": "SeasonPack"}}
        for replies in (
            (page(current | single, other | single),),
            (page(current | pack, other | single),),
            (page(grab(10, second=6, **pack), other | pack),),
            (page(current, other | {"seriesId": 8}),),
            (page(current | {"data": {"releaseType": 1}}),),
            (page(current | {"data": {"guid": "a"}}, other | {"data": {"guid": "b"}}),),
            (page(current, other | {"sourceTitle": "Different"}),),
            (page(current, other | {"date": "2024-01-01T00:00:08Z"}),),
            (page(current, grab(12, 2, second=1)),),
            (page(current, other | {"id": 10}),),
            (page(current, other | {"episodeId": True}),),
            (page(current, other | {"seriesId": 0}),),
            (page(current, other | {"eventType": "downloadFailed"}),),
            (page(current, other | {"downloadId": "a" * 40}),),
            (page(current, other | {"date": None}),),
            (page(current, other | {"date": "2024-01-01T00:00:11Z"}),),
            (page(current) | {"totalRecords": 2},),
            (page(current), page(current, other) | {"totalRecords": 3}),
            (page(current), page(other)),
        ):
            with self.subTest(replies=replies):
                request, paths = self.file(*replies)
                request.assert_not_called()
                self.assertTrue(all(path.startswith("/history?") for path in paths))
                self.assertEqual(self.store.get(TORRENT)["state"], "error")

    def test_release_aliases_cannot_disagree_even_in_refresh(self):
        for data in (
            {"releaseType": "SeasonPack", "ReleaseType": "SingleEpisode"},
            {"ReleaseType": "SeasonPack", "RELEASETYPE": "SingleEpisode"},
            {"guid": "first", "Guid": "second"},
            {"Guid": "first", "gUID": "second"},
        ):
            with self.subTest(data=data):
                first = grab(10, data=data)
                request, _ = self.file(page(first, grab(11, 2, data=data)))
                request.assert_not_called()
                first = grab(10, data=dict(list(data.items())[:1]))
                request, _ = self.file(page(first), page(first, grab(11, 2, data=data)))
                request.assert_not_called()

    def test_explicit_pack_keeps_polling_for_another_distinct_target(self):
        for kind in ("SeasonPack", "MultiEpisode"):
            data = {"ReleaseType": kind, "Guid": "release"}
            first = grab(10, data=data)
            repeated = page(first, grab(11, data=data))
            complete = page(first, grab(12, 2, data=data))
            for refresh in (page(), repeated, TimeoutError()):
                with self.subTest(kind=kind, refresh=refresh):
                    request, paths = self.file(page(first), refresh, complete)
                    self.assertEqual(
                        len([p for p in paths if p.startswith("/history?")]), 3
                    )
                    request.assert_called_once()
                    self.assertNotIn("episode", request.call_args.args[1])
                    with patch.object(self.bridge, "HISTORY_WAIT", 7):
                        request, paths = self.file(page(first), refresh)
                    self.assertGreater(len(paths), 1)
                    self.assertLessEqual(
                        len([p for p in paths if p.startswith("/history?")]), 4
                    )
                    request.assert_not_called()
                    self.assertEqual(
                        self.store.get(TORRENT)["message"], "grab history unavailable"
                    )

    def test_one_episode_season_requires_an_exact_matching_total(self):
        pack = page(grab(10, data={"ReleaseType": "SeasonPack"}))
        single = {"seasonNumber": 1, "statistics": {"totalEpisodeCount": 1}}
        self.series["seasons"] = [single]
        request, paths = self.file(pack)
        request.assert_called_once()
        self.assertEqual(request.call_args.args[1]["episode"], 1)
        self.assertEqual(paths.count("/episode/1"), 1)
        self.assertEqual(paths.count("/series/7"), 1)

        for seasons in (
            [single, single],
            [single | {"seasonNumber": 2}],
            [single | {"statistics": {"episodeCount": 1}}],
            [single | {"statistics": {"totalEpisodeCount": True}}],
            [single | {"statistics": {"totalEpisodeCount": 2}}],
        ):
            with (
                self.subTest(seasons=seasons),
                patch.object(self.bridge, "HISTORY_WAIT", 7),
            ):
                self.series["seasons"] = seasons
                request, _ = self.file(pack)
                request.assert_not_called()

    def test_explicit_pack_cannot_collapse_to_one_episode_number(self):
        data = {"releaseType": "SeasonPack"}
        self.episodes[2]["episodeNumber"] = 1
        request, _ = self.file(page(grab(10, data=data), grab(11, 2, data=data)))
        request.assert_not_called()

    def test_sonarr_get_bounds_and_validates_history_series_and_episode_json(self):
        b = self.bridge
        (self.root / "sonarr-key").write_text("synthetic")
        limit = 1024 * 1024
        for path in ("/history?eventType=1", "/series/7", "/episode/1"):
            with self.subTest(path=path):
                body = b'{"id":7}'.ljust(limit)
                response = io.BytesIO(body)
                response.status = 200
                response.headers = {"Content-Length": str(limit)}
                with patch.object(b.HTTP, "open", return_value=response):
                    self.assertEqual(b.app_get("sonarr", path), {"id": 7})
                for raw, lengths in (
                    (body + b" ", []),
                    (body, [str(limit + 1)]),
                    (body, ["+1"]),
                    (b"{}", ["3"]),
                    (b"{}", ["2", "2"]),
                    (b'{"id":1,"id":2}', []),
                    (b'{"id":NaN}', []),
                    (b"{", []),
                ):
                    response = io.BytesIO(raw)
                    response.status = 200
                    response.headers = Message()
                    for value in lengths:
                        response.headers["Content-Length"] = value
                    with (
                        self.subTest(lengths=lengths, size=len(raw)),
                        patch.object(b.HTTP, "open", return_value=response),
                        self.assertRaises(ValueError),
                    ):
                        b.app_get("sonarr", path)

    def test_duplicate_json_in_refresh_does_not_fall_back_to_initial_grab(self):
        b = self.bridge
        (self.root / "sonarr-key").write_text("synthetic")
        body = json.dumps(page(grab(10))).encode()
        responses = [io.BytesIO(body), io.BytesIO(b'{"records":[],' + body[1:])]
        for response in responses:
            response.status = 200
            response.headers = {}
        with (
            patch.object(b.HTTP, "open", side_effect=responses),
            patch.object(b.time, "sleep"),
            self.assertRaises(ValueError),
        ):
            b.grab_history("sonarr", TORRENT, added_on=START)

    def test_inconsistent_metadata_never_reaches_core(self):
        for series, episode in (
            ({"id": 8}, {}),
            ({"title": " "}, {}),
            ({}, {"seriesId": 8}),
            ({}, {"id": 1}),
            ({}, {"seasonNumber": 2}),
            ({}, {"episodeNumber": 0}),
            ({}, {"episodeNumber": True}),
        ):
            with (
                self.subTest(series=series, episode=episode),
                patch.dict(self.series, series),
                patch.dict(self.episodes[2], episode),
            ):
                request, _ = self.file(page(grab(10), grab(11, 2)))
                request.assert_not_called()
                self.assertEqual(self.store.get(TORRENT)["state"], "error")
