"""Client outcomes use only a complete, bounded page of synthetic history."""

import http.client
import io
import json
import queue
import threading
import time
import urllib.error
import urllib.parse
import weakref
from http.server import BaseHTTPRequestHandler
from unittest.mock import patch

from test_bridge import LocalBridgeTest

NZB = "ab" * 16
TORRENT = "cd" * 20
START = 1704067200  # 2024-01-01 00:00:00 UTC
OBSERVED = START + 10
GRAB = "grabbed"
IMPORT = "downloadFolderImported"
FAIL = "downloadFailed"
IGNORE = "downloadIgnored"


def row(number, event, target=1, second=1, **fields):
    return {
        "id": number,
        "eventType": event,
        "episodeId": target,
        "date": f"2024-01-01T00:00:{second:02d}Z",
        "downloadId": NZB.upper(),
        "sourceTitle": "private fixture",
        **fields,
    }


def page(*rows):
    return {
        "page": 1,
        "pageSize": 250,
        "totalRecords": len(rows),
        "records": list(rows),
    }


def outcome(code, grabs=0, imports=0, failures=0):
    return {"outcome": code, "grabbed": grabs, "imported": imports, "failed": failures}


def matched(code, grabs, imports=0, failures=0):
    return {
        **outcome(code, grabs, imports, failures),
        "import_evidence": {
            "targets": grabs,
            "imported": imports,
            "failed": failures,
            "ignored": 0,
        },
    }


class ClientHistoryChecks(LocalBridgeTest):
    def sonarr(self, *rows):
        return self.bridge.classify_client_history(
            "sonarr-usenet", NZB, page(*rows), observed_at=OBSERVED
        )

    def test_ignored_rows_are_not_terminal_and_count_only_verified_targets(self):
        grabs = [row(1, GRAB), row(2, GRAB, 2), row(3, GRAB, 3)]
        ignored = row(4, IGNORE)
        imported = row(5, IMPORT)
        failed = row(6, FAIL, 2)
        for events, code, imports, failures, count in (
            ([], "unknown", 0, 0, 0),
            ([ignored, dict(ignored), row(7, IGNORE)], "unknown", 0, 0, 2),
            ([ignored, row(7, IGNORE, 2)], "unknown", 0, 0, 2),
            ([ignored, imported], "partial", 1, 0, 1),
            ([ignored, failed], "partial", 0, 1, 1),
            ([ignored, imported, failed], "mixed", 1, 1, 1),
            (
                [imported, row(6, IMPORT, 2), row(7, IMPORT, 3), row(8, IGNORE)],
                "imported",
                3,
                0,
                1,
            ),
        ):
            with self.subTest(events=events):
                result = self.sonarr(*grabs, *events)
                self.assertEqual(result["outcome"], code)
                self.assertEqual(
                    result["import_evidence"],
                    {
                        "targets": 3,
                        "imported": imports,
                        "failed": failures,
                        "ignored": count,
                    },
                )
        for rows in (
            [ignored],
            [*grabs, ignored, imported, row(6, FAIL)],
            [*grabs, ignored, imported, row(6, IMPORT)],
            [*grabs, ignored, imported, row(6, GRAB)],
            [*grabs, ignored, imported, row(6, IMPORT, 4)],
            [*grabs, ignored, imported, row(6, IMPORT, 2, second=11)],
        ):
            with self.subTest(rows=rows):
                result = self.sonarr(*rows)
                self.assertEqual(result["outcome"], "unknown")
                self.assertNotIn("import_evidence", result)

    def test_unattributed_ignored_row_cannot_override_a_valid_import(self):
        no_target = row(4, IGNORE, second=4)
        del no_target["episodeId"]
        for ignored in (
            no_target,
            row(1, IGNORE, second=4),
            row(4, IGNORE, second=1),
            row(4, IGNORE, second=10),
            row(4, IGNORE, target=2, second=4),
            row(4, IGNORE, target=True, second=4),
            row(4, IGNORE, downloadId="a" * 32, second=4),
            row(4, IGNORE, date="private"),
        ):
            with self.subTest(ignored=ignored):
                got = self.sonarr(
                    row(2, GRAB, second=2), row(3, IMPORT, second=3), ignored
                )
                self.assertEqual(got["outcome"], "imported")
                self.assertEqual(got["import_evidence"]["ignored"], 0)

    def test_ignored_rows_do_not_bypass_invalid_page_or_download_identity(self):
        for ignored in (
            row(3, IGNORE, downloadId="private"),
            row(3, IGNORE, downloadId=True),
            row(3, IGNORE, id=False),
            row(2, IGNORE),
        ):
            with self.subTest(ignored=ignored):
                self.assertEqual(
                    self.sonarr(row(1, GRAB), row(2, IMPORT), ignored),
                    outcome("unavailable"),
                )

    def test_reused_movie_hash_excludes_previous_and_late_ignored_rows(self):
        rows = [
            row(1, GRAB),
            row(2, IGNORE, second=2),
            row(3, GRAB, second=4),
            row(4, IGNORE, second=5),
            row(5, IMPORT, second=6),
            row(6, IGNORE, second=10),
        ]
        got = self.bridge.classify_client_history(
            "radarr-cloud",
            TORRENT,
            page(*(dict(item, movieId=4, downloadId=TORRENT) for item in rows)),
            added_on=START + 3,
            completion_on=START + 4,
            observed_at=OBSERVED,
        )
        self.assertEqual(got["outcome"], "imported")
        self.assertEqual(
            got["import_evidence"],
            {"targets": 1, "imported": 1, "failed": 0, "ignored": 1},
        )

    def test_season_pack_needs_all_grabbed_episodes_and_counts_rows_once(self):
        grabs = [row(1, GRAB), row(2, GRAB, 2)]
        first, second = row(3, IMPORT), row(4, IMPORT, 2)
        self.assertEqual(self.sonarr(), outcome("unknown"))
        self.assertEqual(self.sonarr(*grabs), matched("unknown", 2))
        self.assertEqual(self.sonarr(*grabs, first), matched("partial", 2, 1))
        self.assertEqual(self.sonarr(*grabs, row(3, FAIL)), matched("partial", 2, 0, 1))
        self.assertEqual(
            self.sonarr(second, first, *grabs, dict(first), dict(grabs[0])),
            matched("imported", 2, 2),
        )
        self.assertEqual(
            self.sonarr(*grabs, first, row(4, FAIL, 2)), matched("mixed", 2, 1, 1)
        )
        self.assertEqual(
            self.sonarr(*grabs, row(3, FAIL), row(4, FAIL, 2)),
            matched("failed", 2, 0, 2),
        )

    def test_radarr_requires_one_matching_movie_and_exact_download(self):
        grab = row(1, GRAB, movieId=4)
        imported = row(2, IMPORT, movieId=4, downloadId=NZB)
        for rows, expected in (
            ([grab, imported], matched("imported", 1, 1)),
            ([grab, row(2, IMPORT, movieId=3)], outcome("unknown", 1, 1)),
            (
                [grab, row(2, IMPORT, movieId=4, downloadId="a" * 32)],
                matched("unknown", 1),
            ),
            (
                [
                    grab,
                    row(2, GRAB, movieId=5),
                    row(3, FAIL, movieId=4),
                    row(4, FAIL, movieId=5),
                ],
                outcome("unknown", 2, 0, 2),
            ),
        ):
            with self.subTest(expected=expected):
                self.assertEqual(
                    self.bridge.classify_client_history(
                        "radarr-usenet", NZB, page(*rows), observed_at=OBSERVED
                    ),
                    expected,
                )

    def test_ambiguous_attempts_do_not_confirm_a_result(self):
        for rows in (
            [row(1, IMPORT)],
            [row(2, GRAB), row(1, IMPORT)],
            [row(1, GRAB, second=2), row(2, IMPORT)],
            [row(2, GRAB), row(1, IMPORT, second=2)],
            [
                row(1, GRAB, date="2024-01-01T00:00:01.1234567Z"),
                row(2, IMPORT, date="2024-01-01T00:00:01.1234566Z"),
            ],
            [row(1, GRAB), row(2, IMPORT), row(3, GRAB), row(4, FAIL)],
            [row(1, GRAB), row(2, IMPORT), row(3, GRAB, 2), row(4, IMPORT, 2)],
            [row(1, GRAB), row(2, IMPORT), row(3, FAIL)],
            [row(1, GRAB), row(2, IMPORT), row(3, IMPORT)],
            [row(1, GRAB), row(2, IMPORT, 2)],
            [row(1, GRAB), row(2, "episodeFileRenamed")],
            [row(1, GRAB), row(2, IMPORT, second=10)],
            [row(1, GRAB), row(2, FAIL), row(3, IMPORT, second=11)],
        ):
            with self.subTest(rows=rows):
                self.assertEqual(self.sonarr(*rows)["outcome"], "unknown")

    def test_torrent_reuse_excludes_old_grab_and_refuses_uncertain_edges(self):
        def classify(*events, completion=START + 4):
            return self.bridge.classify_client_history(
                "sonarr-cloud",
                TORRENT,
                page(*(dict(event, downloadId=TORRENT.upper()) for event in events)),
                added_on=START + 3,
                completion_on=completion,
                observed_at=OBSERVED + 0.5,
            )

        old = [row(1, GRAB), row(2, FAIL, second=2)]
        current = [row(3, GRAB, second=4), row(4, IMPORT, second=5)]
        self.assertEqual(classify(*old), outcome("unknown"))
        self.assertEqual(classify(*old, *current), matched("imported", 1, 1))
        for edge in ("03Z", "03.999Z"):
            self.assertEqual(
                classify(
                    row(1, GRAB, date="2024-01-01T00:00:" + edge),
                    current[1],
                    completion=None,
                )["outcome"],
                "unknown",
            )
        self.assertEqual(
            classify(current[0], row(4, IMPORT, date="2024-01-01T00:00:10.123+00:00")),
            matched("imported", 1, 1),
        )
        for edge in ("10Z", "10.500Z", "10.999Z", "11Z"):
            self.assertEqual(
                classify(current[0], row(4, IMPORT, date="2024-01-01T00:00:" + edge))[
                    "outcome"
                ],
                "unknown",
            )
        self.assertEqual(
            classify(*current, row(5, GRAB, second=6), row(6, FAIL, second=7))[
                "outcome"
            ],
            "unknown",
        )

    def test_regular_torrent_import_requires_valid_staging_and_excludes_earlier_rows(
        self,
    ):
        def classify(completion, event=IMPORT):
            return self.bridge.classify_client_history(
                "radarr-cloud",
                TORRENT,
                page(
                    row(1, GRAB, second=3, movieId=4, downloadId=TORRENT),
                    row(2, event, second=5, movieId=4, downloadId=TORRENT),
                ),
                added_on=START + 2,
                completion_on=completion,
                observed_at=OBSERVED,
            )

        for completion in (None, True, START + 1, START + 4.0, START + 6, OBSERVED):
            with self.subTest(completion=completion):
                self.assertEqual(classify(completion), outcome("unknown", 1))
        self.assertEqual(classify(START + 4), matched("imported", 1, 1))
        self.assertEqual(classify(START + 5), matched("imported", 1, 1))
        self.assertEqual(classify(None, FAIL), matched("failed", 1, 0, 1))

    def test_admission_second_grabs_need_complete_uncontested_later_imports(self):
        def classify(*events, completion=START + 4):
            return self.bridge.classify_client_history(
                "sonarr-cloud",
                TORRENT,
                page(*(dict(event, downloadId=TORRENT.upper()) for event in events)),
                added_on=START + 3,
                completion_on=completion,
                observed_at=OBSERVED,
            )

        grabs = [row(3, GRAB, second=3), row(4, GRAB, 2, second=3)]
        imports = [row(5, IMPORT, second=5), row(6, IMPORT, 2, second=6)]
        self.assertEqual(classify(*grabs, *imports), matched("imported", 2, 2))
        self.assertEqual(
            classify(*grabs, *imports, completion=START + 3), matched("imported", 2, 2)
        )
        for completion in (
            None,
            START + 2,
            START + 4.0,
            True,
            START + 5,
            START + 6,
            OBSERVED,
        ):
            with self.subTest(completion=completion):
                self.assertEqual(
                    classify(*grabs, *imports, completion=completion),
                    outcome("unknown"),
                )
        for events in (
            [*grabs, imports[0]],
            [*grabs, imports[0], row(6, FAIL, 2, second=6)],
            [*grabs, row(5, FAIL, second=5), row(6, FAIL, 2, second=6)],
            [*grabs, imports[0], row(6, IMPORT, 3, second=6)],
            [*grabs, *imports, row(7, IMPORT, second=8)],
            [*grabs, row(5, IMPORT, second=3), imports[1]],
            [*grabs, row(5, IMPORT, date="2024-01-01T00:00:04.9999999Z"), imports[1]],
            [*grabs, row(5, IMPORT, second=10), imports[1]],
            [row(1, GRAB), row(2, FAIL, second=2), *grabs, *imports],
            [row(1, GRAB, second=3), *grabs, *imports],
            [*grabs, *imports, row(7, GRAB, second=7)],
        ):
            with self.subTest(events=events):
                result = classify(*events)
                self.assertEqual(result["outcome"], "unknown")
                self.assertEqual(result["imported"], 0)

    def test_only_final_whole_second_rows_can_overlap_removal(self):
        for category, identifier in (("sonarr-usenet", NZB), ("radarr-cloud", TORRENT)):
            with self.subTest(category=category):
                self.check_final_second(category, identifier)

    def check_final_second(self, category, identifier):
        def classify(*events, final=True):
            return self.bridge.classify_client_history(
                category,
                identifier,
                page(
                    *(dict(event, downloadId=identifier, movieId=4) for event in events)
                ),
                added_on=START,
                completion_on=START + 3,
                observed_at=OBSERVED + 0.5,
                final=final,
            )

        grab = row(1, GRAB)
        for event, expected in (
            (IMPORT, outcome("imported", 1, 1)),
            (FAIL, outcome("failed", 1, 0, 1)),
        ):
            with self.subTest(category=category, event=event):
                terminal = row(2, event, second=10)
                self.assertEqual(
                    classify(grab, terminal, final=False), outcome("unknown", 1)
                )
                self.assertEqual(classify(grab, terminal), expected)
                self.assertEqual(
                    classify(grab, row(2, event, date="2024-01-01T00:00:10.499Z")),
                    expected,
                )
                for stamp in ("10.500Z", "10.9999999Z", "11Z", "12Z"):
                    self.assertEqual(
                        classify(grab, row(2, event, date="2024-01-01T00:00:" + stamp)),
                        outcome("unknown", 1),
                    )
                for second in (10, 11):
                    self.assertEqual(
                        classify(grab, terminal, row(3, GRAB, second=second)),
                        outcome("unknown", 1),
                    )
                self.assertEqual(
                    classify(grab, terminal, row(3, event, second=11)),
                    outcome("unknown", 1),
                )
                self.assertEqual(classify(terminal), outcome("unknown"))
        with self.subTest(previous_import=True):
            self.assertEqual(
                classify(grab, row(2, IMPORT, second=8), row(3, GRAB, second=10)),
                outcome("unknown", 1, 1),
            )
        if category == "sonarr-usenet":
            self.assertEqual(
                classify(row(1, GRAB, second=10), row(2, FAIL, second=10)),
                outcome("failed", 1, 0, 1),
            )
            self.assertEqual(
                classify(row(2, GRAB, second=10), row(1, FAIL, second=10)),
                outcome("unknown"),
            )
        if category == "radarr-cloud":
            self.assertEqual(
                classify(row(1, GRAB, second=10), row(2, FAIL, second=10)),
                outcome("unknown"),
            )
            self.assertEqual(
                classify(row(1, GRAB, second=10), row(2, IMPORT, second=10)),
                outcome("unknown"),
            )
            self.assertEqual(
                classify(row(1, GRAB, second=0), row(2, IMPORT, second=10)),
                outcome("imported", 1, 1),
            )
            self.assertEqual(
                classify(row(1, GRAB, second=0), row(2, FAIL, second=10)),
                outcome("unknown"),
            )

    def test_complete_page_can_fill_the_cap_but_must_never_truncate(self):
        grabs = [row(i, GRAB, i) for i in range(1, 126)]
        imports = [row(i + 125, IMPORT, i) for i in range(1, 126)]
        self.assertEqual(self.sonarr(*grabs, *imports), matched("imported", 125, 125))
        self.assertEqual(
            self.sonarr(*grabs, *imports, row(251, FAIL)), outcome("unavailable")
        )

    def test_invalid_page_or_conflicting_id_discards_all_evidence(self):
        good = page(row(1, GRAB), row(2, IMPORT))
        for bad in (
            None,
            [],
            {},
            dict(good, page=2),
            dict(good, page=True),
            dict(good, totalRecords=3),
            dict(good, totalRecords=1),
            dict(good, totalRecords=2.0),
            dict(good, pageSize=251),
            dict(good, pageSize=1),
            dict(good, records={}),
            page(None),
            page(row(1, GRAB), row(1, IMPORT)),
            page(row(1, GRAB), row(1, GRAB, target=True), row(2, IMPORT)),
            page(row(1, GRAB), row(1, GRAB, downloadId="b" * 32)),
        ):
            with self.subTest(bad=bad):
                self.assertEqual(
                    self.bridge.classify_client_history(
                        "sonarr-usenet", NZB, bad, observed_at=OBSERVED
                    ),
                    outcome("unavailable"),
                )

    def test_incomplete_or_malformed_rows_cannot_supply_a_result(self):
        for field, values in {
            "id": [0, None, False, "3"],
            "date": [
                None,
                "2024-01-01T00:00:02",
                "2024-02-31T00:00:02Z",
                "2024-01-01T00:00:02+01:00",
            ],
            "episodeId": [None, True, 0, "1"],
            "eventType": [None, [], ""],
            "downloadId": [None, NZB + "x", NZB + "\n"],
        }.items():
            for value in values:
                with self.subTest(field=field, value=value):
                    self.assertEqual(
                        self.sonarr(row(1, GRAB), row(2, IMPORT, **{field: value})),
                        outcome("unavailable"),
                    )

    def test_bad_lookup_cannot_send_requests(self):
        with patch.object(self.bridge.HTTP, "open") as send:
            for category, identifier, added, observed in (
                ("other", NZB, None, OBSERVED),
                ("sonarr-usenet", TORRENT, None, OBSERVED),
                ("sonarr-usenet", None, None, OBSERVED),
                ("sonarr-usenet", "g" * 32, None, OBSERVED),
                ("sonarr-cloud", NZB, START, OBSERVED),
                ("sonarr-cloud", TORRENT, None, OBSERVED),
                ("sonarr-cloud", TORRENT, True, OBSERVED),
                ("sonarr-cloud", TORRENT, OBSERVED + 1, OBSERVED),
                ("sonarr-cloud", TORRENT, START, float("nan")),
            ):
                self.assertEqual(
                    self.bridge.client_history(
                        category, identifier, added_on=added, observed_at=observed
                    ),
                    outcome("unknown"),
                )
            send.assert_not_called()

    def test_missing_key_or_invalid_client_base_fails_before_network(self):
        with patch.object(self.bridge.HTTP, "open") as send:
            key = self.root / "sonarr-key"
            key.write_text("   ")
            self.assertEqual(
                self.bridge.client_history("sonarr-usenet", NZB), outcome("unavailable")
            )
            key.write_text("synthetic")
            for base in (
                "file:///tmp",
                "http://",
                "http://localhost/?x",
                "http://localhost/#x",
            ):
                self.bridge.APPS["sonarr"] = base
                self.assertEqual(
                    self.bridge.client_history("sonarr-usenet", NZB),
                    outcome("unavailable"),
                )
            send.assert_not_called()

    def test_bounded_get_uses_only_mapped_app_and_no_redirects(self):
        requests = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                requests.append((self.path, self.headers.get("X-Api-Key")))
                self.send_response(302 if len(requests) == 2 else 200)
                self.send_header("Location", "/do-not-follow")
                self.end_headers()
                self.wfile.write(
                    json.dumps(page(row(1, GRAB), row(2, IMPORT))).encode()
                )

        self.bridge.APPS["sonarr"] = self.serve(Handler) + "/base"
        (self.root / "sonarr-key").write_text("synthetic\n")
        self.assertEqual(
            self.bridge.client_history("sonarr-usenet", NZB.upper()),
            matched("imported", 1, 1),
        )
        self.assertEqual(
            self.bridge.client_history("sonarr-usenet", NZB.upper()),
            outcome("unavailable"),
        )
        self.assertEqual(len(requests), 2)
        for path, key in requests:
            url = urllib.parse.urlsplit(path)
            self.assertEqual(url.path, "/base/api/v3/history")
            self.assertEqual(
                urllib.parse.parse_qs(url.query),
                {"downloadId": [NZB], "page": ["1"], "pageSize": ["250"]},
            )
            self.assertEqual(key, "synthetic")
        self.bridge.log.assert_not_called()

    def test_bounded_read_and_torrent_mapping(self):
        (self.root / "radarr-key").write_text("synthetic")
        data = page(
            row(1, GRAB, downloadId=TORRENT, movieId=7),
            row(2, FAIL, downloadId=TORRENT, movieId=7),
        )
        body = json.dumps(data).encode().ljust(1024 * 1024)
        with patch.object(self.bridge.HTTP, "open") as send:
            response = send.return_value.__enter__.return_value
            response.status = 200
            response.headers = {"Content-Length": str(len(body))}
            response.read1.side_effect = io.BytesIO(body).read1
            self.assertEqual(
                self.bridge.client_history(
                    "radarr-cloud", TORRENT, added_on=START, observed_at=OBSERVED
                ),
                matched("failed", 1, 0, 1),
            )
            send.assert_called_once()
            self.assertLessEqual(send.call_args.kwargs["timeout"], 5)
            self.assertIn(
                "downloadId=" + TORRENT.upper(), send.call_args.args[0].full_url
            )
            response.read1.assert_called_with(1)
            response.read.assert_not_called()

    def test_slow_trickle_reaches_total_deadline_even_if_socket_stays_active(self):
        (self.root / "sonarr-key").write_text("synthetic")
        body = json.dumps(page(row(1, GRAB), row(2, IMPORT))).encode()
        with (
            patch.object(self.bridge.HTTP, "open") as send,
            patch.object(self.bridge.time, "monotonic", return_value=0) as clock,
        ):
            response = send.return_value.__enter__.return_value
            response.status = 200
            response.headers = {}
            stream = io.BytesIO(body)

            def trickle(size):
                clock.return_value += 1
                return stream.read1(min(size, 8))

            response.read1.side_effect = trickle
            response.read.return_value = body
            self.assertEqual(
                self.bridge.client_history("sonarr-usenet", NZB), outcome("unavailable")
            )
            self.assertGreater(response.read1.call_count, 1)
            self.assertLessEqual(response.read1.call_count, 5)
            response.read.assert_not_called()
            self.bridge.log.assert_not_called()

    def test_failed_or_truncated_reads_expose_no_private_data(self):
        def check():
            self.assertEqual(
                self.bridge.client_history("sonarr-usenet", NZB), outcome("unavailable")
            )
            self.bridge.log.assert_not_called()

        check()
        (self.root / "sonarr-key").write_text("synthetic")
        body = json.dumps(page(row(1, GRAB), row(2, IMPORT))).encode()
        with patch.object(self.bridge.HTTP, "open") as send:
            response = send.return_value.__enter__.return_value
            response.status = 200
            for raw, headers in (
                (b"{", {}),
                (b'{"totalRecords":3,' + body[1:], {}),
                (b'{"extra":NaN,' + body[1:], {}),
                (body, {"Content-Length": "+" + str(len(body))}),
                (body.ljust(1024 * 1024 + 1), {}),
                (body, {"Content-Length": str(len(body) + 1)}),
                (body, {"Content-Length": "invalid"}),
            ):
                response.read1.side_effect = io.BytesIO(raw).read1
                response.headers = headers
                check()
            response.headers = {}
            response.status = 206
            check()
            for error in (
                TimeoutError("private"),
                http.client.IncompleteRead(b"private"),
            ):
                send.side_effect = error
                check()


def staged_nzb(number=1, status="Completed"):
    return {"category": "sonarr-usenet", "nzo_id": f"{number:032x}", "status": status}


def staged_torrent(state="stoppedUP"):
    return {
        "category": "radarr-cloud",
        "hash": TORRENT,
        "added_on": START,
        "state": state,
    }


class ClientHistoryObserverChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.clock = self.enterContext(patch.object(self.bridge, "time", wraps=time))
        self.clock.sleep.return_value = None
        self.rows = []
        self.finals = queue.Queue()
        self.real_lookup = self.bridge.client_history
        lookup = patch.object(
            self.bridge, "client_history", return_value=outcome("unknown")
        )
        self.lookup = lookup.start()
        self.addCleanup(lookup.stop)

    def staged(self, offset, limit):
        return self.rows[offset : offset + limit]

    def final(self, category, result, *, jobs, overflow):
        self.finals.put((category, result, jobs, overflow))

    def observer(self, **options):
        observer = self.bridge.ClientHistoryObserver(self.staged, self.final, **options)
        self.addCleanup(observer.close)
        return observer

    def wait_outcome(self, observer, job, expected):
        deadline = time.monotonic() + 3
        while observer.outcome(job) != expected and time.monotonic() < deadline:
            time.sleep(0.005)
        self.assertEqual(observer.outcome(job), expected)

    def test_worker_waits_without_holding_lock_and_does_not_extend_late_cutoff(self):
        b = self.bridge
        observer = self.observer()
        waiting, release = threading.Event(), threading.Event()
        self.addCleanup(release.set)

        def pause(seconds):
            waiting.set()
            release.wait(3)

        (self.root / "sonarr-key").write_text("synthetic")
        self.lookup.side_effect = self.real_lookup
        clock = self.clock
        late = staged_nzb(2)
        with patch.object(b.HTTP, "open") as send:
            clock.time.return_value = OBSERVED + 0.25
            clock.sleep.side_effect = pause
            response = send.return_value.__enter__.return_value
            response.status = 200
            response.headers = {}
            response.read1.side_effect = [
                json.dumps(page(row(1, GRAB), row(2, IMPORT, second=10))).encode(),
                b"",
                json.dumps(
                    page(
                        row(1, GRAB, downloadId=late["nzo_id"]),
                        row(2, FAIL, second=11, downloadId=late["nzo_id"]),
                    )
                ).encode(),
                b"",
            ]
            observer.start()
            self.assertTrue(observer.removed(dict(staged_nzb(), nzo_id=NZB)))
            self.assertTrue(waiting.wait(1))
            self.lookup.assert_not_called()
            self.assertTrue(observer.removed(late, observed_at=OBSERVED + 0.75))
            clock.time.return_value = OBSERVED + 30
            release.set()
            self.assertEqual(self.finals.get(timeout=3)[1], outcome("imported", 1, 1))
            self.assertEqual(self.finals.get(timeout=3)[1], outcome("unknown", 1))
            clock.sleep.assert_called_once_with(0.75)

    def history_request(self, app="sonarr"):
        (self.root / f"{app}-key").write_text("synthetic")
        self.lookup.side_effect = self.real_lookup
        send = self.enterContext(patch.object(self.bridge.HTTP, "open"))
        response = send.return_value.__enter__.return_value
        response.status = 200
        response.headers = {}
        return send, response

    def test_final_timeout_retries_same_get_and_counts_once_without_reusing_hash(self):
        send, response = self.history_request("radarr")
        entered, release = threading.Event(), threading.Event()

        def read(size):
            if not entered.is_set():
                entered.set()
                release.wait(3)
                raise TimeoutError
            return stream.read1(size)

        data = page(
            row(1, GRAB, downloadId=TORRENT, movieId=4),
            row(2, IMPORT, second=10, downloadId=TORRENT, movieId=4),
        )
        stream = io.BytesIO(json.dumps(data).encode())
        response.read1.side_effect = read
        old = dict(staged_torrent(), completion_on=START + 2)
        observer = self.observer()
        self.addCleanup(release.set)
        observer.start()
        self.assertTrue(observer.removed(old, observed_at=OBSERVED + 0.25))
        self.assertTrue(entered.wait(2))
        self.assertFalse(observer.removed(old))
        release.set()
        self.assertEqual(
            self.finals.get(timeout=3),
            ("radarr-cloud", outcome("imported", 1, 1), 1, False),
        )
        self.assertEqual(observer.outcome(old), "unknown")
        self.assertTrue(observer.close())
        self.assertTrue(self.finals.empty())
        self.assertEqual(send.call_count, 2)
        first, retry = send.call_args_list
        self.assertEqual(first.args[0].get_method(), "GET")
        self.assertEqual(first.args[0].full_url, retry.args[0].full_url)
        self.assertEqual(first.kwargs["timeout"], 5)
        self.assertEqual(retry.kwargs["timeout"], 2)

    def test_wrapped_timeout_cannot_credit_a_later_grab_on_the_same_hash(self):
        send, response = self.history_request("radarr")
        send.side_effect = [urllib.error.URLError(TimeoutError()), send.return_value]
        data = page(
            row(1, GRAB, second=11, downloadId=TORRENT, movieId=4),
            row(2, IMPORT, second=12, downloadId=TORRENT, movieId=4),
        )
        response.read1.side_effect = io.BytesIO(json.dumps(data).encode()).read1
        self.clock.time.return_value = OBSERVED + 30
        observer = self.observer()
        observer._finish(dict(staged_torrent(), completion_on=START + 2), OBSERVED)
        self.assertEqual(send.call_count, 2)
        self.assertEqual(self.finals.get_nowait()[1], outcome("unknown"))
        self.assertTrue(self.finals.empty())

        send.side_effect = None
        response.read1.side_effect = io.BytesIO(json.dumps(data).encode()).read1
        replacement = dict(
            staged_torrent(), added_on=OBSERVED, completion_on=OBSERVED + 2
        )
        observer._finish(replacement, OBSERVED + 3)
        self.assertEqual(self.finals.get_nowait()[1], outcome("imported", 1, 1))
        self.assertEqual(send.call_count, 3)

    def test_live_timeout_and_expired_final_backoff_do_not_send_a_second_get(self):
        send, _ = self.history_request()
        send.side_effect = TimeoutError
        observer = self.observer()
        job = staged_nzb()
        self.rows = [job]
        self.assertTrue(observer._batch())
        observer._poll()
        self.assertEqual(observer.outcome(job), "unavailable")
        send.assert_called_once()
        self.assertTrue(self.finals.empty())

        self.clock.monotonic.return_value = 0

        def delayed(*args):
            self.clock.monotonic.return_value = 7
            return False

        with patch.object(observer._condition, "wait_for", side_effect=delayed) as stop:
            observer._finish(job, OBSERVED)
            stop.assert_called_once()
        self.assertEqual(send.call_count, 2)
        self.assertEqual(self.finals.get_nowait()[1], outcome("unavailable"))

    def test_slow_final_body_shares_deadline_and_second_timeout_is_terminal(self):
        send, response = self.history_request()
        clock = self.clock.monotonic
        job = dict(staged_nzb(), nzo_id=NZB)
        for elapsed, attempts in ((5.5, 2), (6.95, 1), (8, 1)):
            with self.subTest(elapsed=elapsed):
                clock.return_value = 0
                send.reset_mock()

                def trickle(size, elapsed=elapsed):
                    clock.return_value += elapsed
                    return b" "

                response.read1.side_effect = trickle
                self.observer()._finish(job, OBSERVED)
                self.assertEqual(self.finals.get_nowait()[1], outcome("unavailable"))
                self.assertTrue(self.finals.empty())
                self.assertEqual(send.call_count, attempts)
                if attempts == 2:
                    self.assertEqual(send.call_args.kwargs["timeout"], 1.5)
        self.bridge.log.assert_not_called()

    def test_final_denied_malformed_unknown_and_other_failures_never_retry(self):
        send, response = self.history_request()
        job = dict(staged_nzb(), nzo_id=NZB)
        for error, raw, expected in (
            (
                urllib.error.HTTPError("url", 403, "denied", {}, None),
                b"",
                "unavailable",
            ),
            (urllib.error.URLError(OSError()), b"", "unavailable"),
            (http.client.IncompleteRead(b""), b"", "unavailable"),
            (None, b"{", "unavailable"),
            (None, json.dumps(page()).encode(), "unknown"),
        ):
            with self.subTest(expected=expected):
                send.reset_mock()
                send.side_effect = error
                response.read1.side_effect = io.BytesIO(raw).read1
                self.observer()._finish(job, OBSERVED)
                send.assert_called_once()
                self.assertEqual(self.finals.get_nowait()[1], outcome(expected))
        self.bridge.log.assert_not_called()

    def test_close_cancels_final_backoff_without_another_request(self):
        send, _ = self.history_request()
        send.side_effect = TimeoutError
        observer = self.observer()
        waiting = threading.Event()
        wait = observer._condition.wait_for

        def backoff(predicate, timeout):
            waiting.set()
            return wait(predicate, 3)

        with patch.object(observer._condition, "wait_for", side_effect=backoff) as stop:
            self.assertTrue(observer.removed(staged_nzb(), observed_at=OBSERVED))
            observer.start()
            self.assertTrue(waiting.wait(1))
            self.assertTrue(observer.close())
            self.assertEqual(stop.call_args.args[1], 0.1)
        send.assert_called_once()
        self.assertEqual(self.finals.get_nowait()[1], outcome("unavailable"))
        self.assertTrue(self.finals.empty())

    def test_final_wait_is_capped_even_if_the_wall_clock_moves_back(self):
        self.clock.time.return_value = OBSERVED - 2
        observer = self.observer()
        observer.start()
        self.assertTrue(observer.removed(staged_nzb(), observed_at=OBSERVED))
        self.assertEqual(self.finals.get(timeout=3)[1], outcome("unknown"))
        self.clock.sleep.assert_called_once_with(1)
        self.assertEqual(self.lookup.call_args.kwargs["observed_at"], OBSERVED)

    def test_idle_until_started_and_fair_bounded_scans_skip_unstaged(self):
        self.rows = [
            staged_nzb(5, "Queued"),
            staged_nzb(6, "Paused"),
            staged_nzb(7, "Failed"),
            staged_torrent("error"),
            staged_torrent("metaDL"),
            staged_nzb(),
            staged_torrent(),
            staged_nzb(2),
        ]
        calls = queue.Queue()

        def lookup(category, identifier, *, added_on, **kwargs):
            calls.put((identifier, added_on))
            return outcome("unavailable")

        self.lookup.side_effect = lookup
        observer = self.observer(batch_size=2, interval=0.01)
        self.lookup.assert_not_called()
        observer.start()
        cycle = [
            (self.rows[5]["nzo_id"], None),
            (TORRENT, START),
            (self.rows[7]["nzo_id"], None),
        ]
        self.assertEqual([calls.get(timeout=3) for _ in range(6)], cycle * 2)
        self.wait_outcome(observer, self.rows[7], "unavailable")
        self.assertEqual(observer.outcome(self.rows[1]), "unknown")
        self.assertTrue(self.finals.empty())

    def test_repeated_polls_and_restart_count_season_only_on_final_removal(self):
        job = dict(staged_nzb(), nzo_id=NZB)
        self.rows = [job]
        grabs = [row(1, GRAB), row(2, GRAB, 2)]
        complete = page(*grabs, row(3, IMPORT), row(4, IMPORT, 2))
        pages = iter([page(), page(*grabs), page(*grabs, row(3, IMPORT)), complete])
        repeated = threading.Event()

        def lookup(category, identifier, *, retry_wait, **kwargs):
            records = next(pages, None)
            if records is None:
                repeated.set()
                records = complete
            return self.bridge.classify_client_history(
                category, identifier, records, **kwargs
            )

        self.lookup.side_effect = lookup
        first = self.observer(interval=0.01)
        first.start()
        self.assertTrue(repeated.wait(3))
        self.wait_outcome(first, job, "imported")
        first.close()
        self.assertTrue(self.finals.empty())
        restored = dict(job)
        self.rows = [restored]
        second = self.observer(interval=60)
        self.assertEqual(second.outcome(restored), "unknown")
        second.start()
        self.wait_outcome(second, restored, "imported")
        self.assertTrue(self.finals.empty())
        self.rows = []
        self.assertTrue(second.removed(restored, observed_at=OBSERVED))
        self.assertFalse(second.removed(restored, observed_at=OBSERVED))
        self.assertEqual(
            self.finals.get(timeout=3),
            ("sonarr-usenet", outcome("imported", 2, 2), 1, False),
        )
        self.assertFalse(second.removed(restored))
        self.assertEqual(second.outcome(restored), "unknown")
        self.assertTrue(self.finals.empty())
        self.lookup.assert_called_with(
            "sonarr-usenet",
            NZB,
            added_on=None,
            completion_on=None,
            observed_at=OBSERVED,
            final=True,
            staged=True,
            retry_wait=second._retry_wait,
        )

    def test_failed_or_held_removals_only_use_asynchronous_finals(self):
        self.lookup.return_value = outcome("failed", 1, 0, 1)
        observer = self.observer(interval=60)
        observer.start()
        for job in (
            staged_nzb(1, "Failed"),
            staged_nzb(2, "Paused"),
            staged_torrent("error"),
        ):
            self.assertTrue(observer.removed(job))
            self.assertEqual(
                self.finals.get(timeout=3),
                (job["category"], outcome("failed", 1, 0, 1), 1, False),
            )
        for job in (staged_nzb(3, "Queued"), staged_torrent("metaDL"), {}):
            self.assertFalse(observer.removed(job))
        self.assertEqual(self.lookup.call_count, 3)

    def test_unstaged_removals_never_confirm_imports_or_credit_import_rows(self):
        observer = self.observer()
        observer.start()
        self.lookup.return_value = outcome("imported", 1, 1)
        for job in (
            staged_nzb(1, "Failed"),
            staged_nzb(2, "Paused"),
            dict(staged_torrent("error"), completion_on=START + 2),
        ):
            with self.subTest(status=job.get("status", job.get("state"))):
                self.assertTrue(observer.removed(job))
                self.assertEqual(
                    self.finals.get(timeout=3),
                    (job["category"], outcome("unknown", 1), 1, False),
                )
        self.lookup.return_value = outcome("mixed", 2, 1, 1)
        self.assertTrue(observer.removed(staged_nzb(3, "Paused")))
        self.assertEqual(
            self.finals.get(timeout=3),
            ("sonarr-usenet", outcome("unknown", 2, 0, 1), 1, False),
        )

    def test_held_removal_keeps_only_confirmed_whole_second_failure_pairs(self):
        self.lookup.side_effect = self.real_lookup
        (self.root / "sonarr-key").write_text("synthetic")
        observer = self.observer()
        observer.start()
        with patch.object(self.bridge.HTTP, "open") as send:
            response = send.return_value.__enter__.return_value
            response.status = 200
            response.headers = {}
            for terminal, expected in (
                (IMPORT, outcome("unknown")),
                (FAIL, outcome("failed", 1, 0, 1)),
            ):
                with self.subTest(terminal=terminal):
                    data = page(row(1, GRAB, second=10), row(2, terminal, second=10))
                    response.read1.side_effect = [json.dumps(data).encode(), b""]
                    job = dict(staged_nzb(status="Paused"), nzo_id=NZB)
                    self.assertTrue(observer.removed(job, observed_at=OBSERVED + 0.5))
                    self.assertEqual(self.finals.get(timeout=3)[1], expected)

    def test_staged_radarr_passes_completion_to_live_and_final_lookup(self):
        self.lookup.side_effect = self.real_lookup
        (self.root / "radarr-key").write_text("synthetic")
        job = dict(staged_torrent(), completion_on=START + 2)
        self.rows = [job]
        data = page(
            row(1, GRAB, second=0, downloadId=TORRENT, movieId=4),
            row(2, IMPORT, second=3, downloadId=TORRENT, movieId=4),
        )
        with patch.object(self.bridge.HTTP, "open") as send:
            response = send.return_value.__enter__.return_value
            response.status = 200
            response.headers = {}
            raw = json.dumps(data).encode()
            response.read1.side_effect = [raw, b"", raw, b""]
            observer = self.observer(interval=60)
            observer.start()
            self.wait_outcome(observer, job, "imported")
            self.rows = []
            self.assertTrue(observer.removed(job, observed_at=OBSERVED))
            self.assertEqual(
                self.finals.get(timeout=3),
                ("radarr-cloud", outcome("imported", 1, 1), 1, False),
            )
            self.assertEqual(send.call_count, 2)

    def test_slow_live_read_does_not_block_removal_or_pollute_replacement(self):
        old = staged_torrent()
        replacement = dict(old)
        self.rows = [old]
        started, release, returned = (
            threading.Event(),
            threading.Event(),
            threading.Event(),
        )

        def lookup(*args, **kwargs):
            if not started.is_set():
                started.set()
                release.wait(5)
                return outcome("imported", 1, 1)
            return outcome("unknown")

        self.lookup.side_effect = lookup
        observer = self.observer(interval=60)
        self.addCleanup(release.set)
        observer.start()
        self.assertTrue(started.wait(3))
        self.rows = [replacement]

        def remove():
            observer.removed(old, observed_at=OBSERVED)
            returned.set()

        worker = threading.Thread(target=remove, daemon=True)
        worker.start()
        self.assertTrue(returned.wait(1))
        worker.join(1)
        self.assertTrue(self.finals.empty())
        release.set()
        self.assertEqual(
            self.finals.get(timeout=3), ("radarr-cloud", outcome("unknown"), 1, False)
        )
        self.assertEqual(observer.outcome(replacement), "unknown")
        self.assertEqual(observer.outcome(old), "unknown")
        self.lookup.assert_called_with(
            "radarr-cloud",
            TORRENT,
            added_on=START,
            completion_on=None,
            observed_at=OBSERVED,
            final=True,
            staged=True,
            retry_wait=observer._retry_wait,
        )

    def test_final_priority_does_not_starve_pending_live_reads(self):
        self.rows = [staged_nzb(1), staged_nzb(2)]
        calls = queue.Queue()
        release = threading.Event()

        def lookup(category, identifier, **kwargs):
            calls.put(int(identifier, 16))
            release.wait(5)
            return outcome("unknown")

        self.lookup.side_effect = lookup
        observer = self.observer(interval=60, batch_size=2)
        self.addCleanup(release.set)
        observer.start()
        self.assertEqual(calls.get(timeout=3), 1)
        for i in (3, 4, 5):
            observer.removed(staged_nzb(i))
        release.set()
        self.assertEqual([calls.get(timeout=3) for _ in range(4)], [3, 4, 2, 5])

    def test_queue_overflow_coalesces_unavailable_without_extra_requests(self):
        self.rows = [staged_nzb(1)]
        started, release = threading.Event(), threading.Event()

        def lookup(*args, **kwargs):
            started.set()
            release.wait(5)
            return outcome("unknown")

        self.lookup.side_effect = lookup
        observer = self.observer(interval=60, capacity=1)
        self.addCleanup(release.set)
        observer.start()
        self.assertTrue(started.wait(3))
        queued = staged_nzb(2)
        observer.removed(queued)
        observer.removed(staged_nzb(3))
        observer.removed(staged_nzb(4))
        self.assertFalse(observer.removed(queued))
        self.assertTrue(self.finals.empty())
        release.set()
        self.assertCountEqual(
            [self.finals.get(timeout=3) for _ in range(2)],
            [
                ("sonarr-usenet", outcome("unknown"), 1, False),
                ("sonarr-usenet", outcome("unavailable"), 2, True),
            ],
        )
        self.assertEqual(self.lookup.call_count, 2)

    def test_cached_evidence_expires_and_is_specific_to_original_row(self):
        old, current = staged_nzb(1), staged_nzb(2)
        self.rows = [old, current]
        self.lookup.return_value = outcome("imported", 1, 1)
        observer = self.observer(interval=60, capacity=1, max_age=0.25)
        observer.start()
        self.wait_outcome(observer, current, "imported")
        self.assertEqual(observer.outcome(dict(current)), "unknown")
        self.assertEqual(observer.outcome(old), "unknown")
        self.wait_outcome(observer, current, "unknown")
        self.assertEqual(self.lookup.call_count, 2)

    def test_close_is_bounded_even_while_client_stalls(self):
        self.rows = [staged_nzb()]
        started, release = threading.Event(), threading.Event()

        def lookup(*args, **kwargs):
            started.set()
            release.wait(5)
            return outcome("imported", 1, 1)

        self.lookup.side_effect = lookup
        observer = self.observer()
        self.addCleanup(release.set)
        observer.start()
        self.assertTrue(started.wait(3))
        self.assertFalse(observer.close(timeout=0))
        self.assertFalse(observer.removed(staged_nzb(2)))
        release.set()
        self.assertTrue(observer.close(timeout=3))
        self.assertEqual(observer.outcome(self.rows[0]), "unknown")
        self.assertTrue(self.finals.empty())

    def test_worker_survives_lookup_and_callback_errors_without_private_logs(self):
        self.lookup.side_effect = [RuntimeError("private"), outcome("imported", 1, 1)]
        received = queue.Queue()

        def final(category, result, **kwargs):
            received.put(result)
            raise OSError("private")

        self.final = final
        observer = self.observer()
        observer.start()
        observer.removed(staged_nzb(1))
        observer.removed(staged_nzb(2))
        self.assertEqual(received.get(timeout=3), outcome("unavailable"))
        self.assertEqual(received.get(timeout=3), outcome("imported", 1, 1))
        observer.close()
        self.assertTrue(self.bridge.log.called)
        self.assertNotIn("private", repr(self.bridge.log.call_args_list))

    def test_saturated_removals_cannot_restore_an_inflight_observation(self):
        old = staged_nzb(1)
        self.rows = [old]
        started, release = threading.Event(), threading.Event()

        def lookup(*args, **kwargs):
            started.set()
            release.wait(5)
            return outcome("imported", 1, 1)

        self.lookup.side_effect = lookup
        observer = self.observer(interval=60, capacity=1)
        self.addCleanup(release.set)
        observer.start()
        self.assertTrue(started.wait(3))
        self.rows = []
        for job in (staged_nzb(2), old, staged_nzb(3)):
            observer.removed(job)
        release.set()
        for _ in range(2):
            self.finals.get(timeout=3)
        self.assertEqual(observer.outcome(old), "unknown")

    def test_overflow_cancels_pending_rows_even_during_snapshot(self):
        for during_snapshot in (False, True):
            with self.subTest(during_snapshot=during_snapshot):
                self.check_cancelled_batch(during_snapshot)

    def check_cancelled_batch(self, during_snapshot):
        first, removed = staged_nzb(1), staged_nzb(2)
        started, release, rescanned = (
            threading.Event(),
            threading.Event(),
            threading.Event(),
        )
        calls = []

        def snapshot(offset, limit):
            if started.is_set():
                rescanned.set()
                return []
            if during_snapshot:
                started.set()
                release.wait(5)
            return [first, removed]

        def lookup(category, identifier, **kwargs):
            calls.append(int(identifier, 16))
            if not started.is_set():
                started.set()
                release.wait(5)
            return outcome("imported", 1, 1)

        self.staged = snapshot
        self.lookup.side_effect = lookup
        observer = self.observer(batch_size=2, capacity=1, interval=0.05)
        self.addCleanup(release.set)
        observer.start()
        self.assertTrue(started.wait(3))
        # Fill the final queue, then overflow twice to evict the earlier
        # marker while the removed row is still in the live batch.
        for job in (staged_nzb(3), removed, staged_nzb(4)):
            self.assertTrue(observer.removed(job))
        release.set()
        self.assertCountEqual(
            [self.finals.get(timeout=3) for _ in range(2)],
            [
                ("sonarr-usenet", outcome("imported", 1, 1), 1, False),
                ("sonarr-usenet", outcome("unavailable"), 2, True),
            ],
        )
        self.assertTrue(rescanned.wait(3))
        self.assertNotIn(2, calls)
        self.assertEqual(observer.outcome(removed), "unknown")
        self.assertTrue(observer.close())

    def test_idle_observer_releases_removed_row_after_duplicate_guard_expires(self):
        class Job(dict):
            pass

        released = threading.Event()
        job = Job(staged_nzb(), name="synthetic", content_path="fixture")
        weakref.finalize(job, released.set)
        observer = self.observer(interval=60, max_age=0.1)
        observer.start()
        self.assertTrue(observer.removed(job))
        self.finals.get(timeout=3)
        del job
        self.assertTrue(released.wait(2))
        self.assertEqual(self.lookup.call_count, 1)

    def test_worker_recovers_after_snapshot_error_and_does_not_lock_callbacks(self):
        calls = queue.Queue()
        started, release = threading.Event(), threading.Event()

        def snapshot(offset, limit):
            if not started.is_set():
                started.set()
                raise RuntimeError("private")
            calls.put(observer.outcome(staged_nzb()))
            return []

        def final(category, result, **kwargs):
            calls.put(observer.outcome(staged_nzb()))
            release.wait(5)

        self.staged = snapshot
        self.final = final
        observer = self.observer(interval=0.01)
        self.addCleanup(release.set)
        observer.start()
        self.assertEqual(calls.get(timeout=3), "unknown")
        self.assertTrue(observer.removed(staged_nzb(1)))
        self.assertEqual(calls.get(timeout=3), "unknown")
        self.assertTrue(observer.removed(staged_nzb(2)))
        release.set()
        self.assertTrue(observer.close(timeout=3))
        self.assertEqual(self.lookup.call_count, 2)
        self.assertNotIn("private", repr(self.bridge.log.call_args_list))

    def test_limits_cannot_disable_expiry_or_bound_checks(self):
        for options in (
            {"batch_size": 0},
            {"batch_size": 1.5},
            {"capacity": 0},
            {"interval": float("nan")},
            {"max_age": float("inf")},
        ):
            with self.subTest(options=options), self.assertRaises(ValueError):
                self.observer(**options)
