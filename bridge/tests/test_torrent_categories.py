"""Pin qBittorrent's category-filtered view of one Bridge job per torrent."""

import json
import time
from pathlib import Path
from unittest.mock import Mock, patch
from urllib.parse import urlencode
from urllib.request import Request

from test_bridge import LocalBridgeTest, synthetic_torrent


class TorrentCategoryChecks(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        b = self.bridge
        b.LINK_ROOT.mkdir()
        self.journal = self.root / "torrents.json"
        b.Bridge.store = b.Store(self.journal)
        b.Bridge.sessions.add("synthetic")
        b.library_request = lambda app, *args, **kwargs: {
            "type": "movie" if app == "radarr" else "tv"
        }
        b.request = Mock(
            return_value={"files": [{"fuse_path": "synthetic/input.mkv", "size": 10}]}
        )
        self.base = self.serve(b.Bridge) + "/api/v2/torrents/"

    def call(self, path, body=None, content_type="application/x-www-form-urlencoded"):
        headers = {"Cookie": "SID=synthetic", "Content-Type": content_type}
        req = Request(self.base + path, data=body, headers=headers)
        with self.bridge.HTTP.open(req, timeout=3) as response:
            self.assertEqual(response.status, 200)
            return response.read()

    def add(self, category, *torrents, expected=b"Ok."):
        body = (
            b'--fixture\r\nContent-Disposition: form-data; name="category"\r\n\r\n'
            + category.encode()
            + b"\r\n"
        )
        for data in torrents:
            body += (
                b'--fixture\r\nContent-Disposition: form-data; name="torrents"; '
                b'filename="sample.torrent"\r\nContent-Type: application/x-bittorrent\r\n\r\n'
                + data
                + b"\r\n"
            )
        body += b"--fixture--\r\n"
        content_type = "multipart/form-data; boundary=fixture"
        self.assertEqual(self.call("add", body, content_type), expected)

    def wait_for_filing(self):
        store = self.bridge.Bridge.store
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline:
            with store.lock:
                if not store.workers:
                    break
            time.sleep(0.01)
        else:
            self.fail("filing workers did not finish")

    def assert_routing(self, expected):
        self.wait_for_filing()
        b = self.bridge
        self.assertCountEqual(
            [call.args[1]["hash"] for call in b.request.call_args_list], expected
        )
        saved = b.load_torrents(self.journal)
        self.assertEqual({key: row["category"] for key, row in saved.items()}, expected)
        for category in (None, "sonarr-cloud", "radarr-cloud"):
            path = "info" if category is None else "info?category=" + category
            rows = json.loads(self.call(path))
            self.assertCountEqual(
                [(row["hash"], row["category"]) for row in rows],
                [
                    (key, owner)
                    for key, owner in expected.items()
                    if category in (None, owner)
                ],
            )
            for row in rows:
                self.assertEqual((row["state"], row["progress"]), ("stoppedUP", 1))
                folder = Path(row["content_path"])
                self.assertEqual(folder.parent, b.LINK_ROOT / row["category"])
                self.assertEqual(row["save_path"], str(folder.parent))
                self.assertEqual(str(folder), saved[row["hash"]]["content_path"])
                self.assertTrue((folder / "input.mkv").is_symlink())
        return saved

    def check_warnings(self, *pairs):
        messages = [
            call.args[0]
            for call in self.bridge.log.call_args_list
            if call.args[0].startswith("Torrent category warning")
        ]
        self.assertEqual(
            messages,
            [
                f"Torrent category warning. {source} requested a torrent owned by {owner}. "
                "No new job was queued for this duplicate. "
                "Check the unfiltered torrent list and client categories."
                for source, owner in pairs
            ],
        )
        self.bridge.log.reset_mock()

    def check_order(self, first, second):
        torrent, key = synthetic_torrent(b"7:privatei1e")
        self.add(first, torrent)
        original = self.assert_routing({key: first})
        self.add(first, torrent)
        self.assertEqual(self.assert_routing({key: first}), original)
        self.check_warnings()
        self.add(second, torrent)
        self.assertEqual(self.assert_routing({key: first}), original)
        self.check_warnings((second, first))
        move = urlencode({"hashes": key, "category": second}).encode()
        self.assertEqual(self.call("setCategory", move), b"")
        self.assertEqual(self.assert_routing({key: first}), original)

        # One mixed request should file only the new hash, even with the same name.
        distinct = torrent.replace(bytes(20), b"x" * 20)
        other = self.bridge.torrent_identity(distinct)[0]
        self.assertNotEqual(other, key)
        self.add(second, torrent, distinct, torrent)
        expected = {key: first, other: second}
        both = self.assert_routing(expected)
        self.assertEqual(both[key], original[key])
        self.check_warnings((second, first))
        self.bridge.Bridge.store = self.bridge.Store(self.journal)
        self.assertEqual(self.assert_routing(expected), both)
        self.check_warnings()
        self.add(first, distinct)
        self.assertEqual(self.assert_routing(expected), both)
        self.check_warnings((first, second))

    def test_sonarr_first(self):
        self.check_order("sonarr-cloud", "radarr-cloud")

    def test_radarr_first(self):
        self.check_order("radarr-cloud", "sonarr-cloud")

    def test_failed_hash_can_be_filed_in_another_category(self):
        torrent, key = synthetic_torrent(b"7:privatei1e")
        core = self.bridge.request
        core.side_effect = [{"files": []}, core.return_value]
        self.add("radarr-cloud", torrent)
        self.wait_for_filing()
        core.assert_called_once()
        (failed,) = json.loads(self.call("info?category=radarr-cloud"))
        self.assertEqual((failed["hash"], failed["state"]), (key, "error"))

        core.reset_mock()
        self.add("sonarr-cloud", torrent)
        self.assert_routing({key: "sonarr-cloud"})
        self.check_warnings()

    def test_only_accepted_adds_warn_for_a_queued_hash(self):
        torrent, key = synthetic_torrent(b"7:privatei1e")
        self.pending_job(self.bridge.Bridge.store, key, "Synthetic", "sonarr-cloud")
        original = self.journal.read_bytes()
        self.add("unlisted", torrent, expected=b"Fails.")
        self.add("radarr-cloud", torrent, b"invalid", expected=b"Fails.")
        distinct = torrent.replace(bytes(20), b"x" * 20)
        with patch.object(self.bridge, "FILING_CAPACITY", 0):
            self.add("radarr-cloud", torrent, distinct, expected=b"Fails.")
        self.check_warnings()
        self.add("radarr-cloud", torrent, torrent)
        self.check_warnings(("radarr-cloud", "sonarr-cloud"))
        self.assertEqual(self.journal.read_bytes(), original)
        self.bridge.request.assert_not_called()
