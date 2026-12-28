"""Synthetic indexer and Flodni endpoints for the Docker integration test."""

import base64
import hashlib
import json
import time
from email.utils import formatdate
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlsplit
from xml.etree import ElementTree as XML

FIXTURES = Path("/fixtures")
ROOT = "http://upstream:9080"
CAPS = b"""<caps>
<server title="Synthetic indexer"/>
<limits max="100" default="100"/>
<searching>
<search available="yes" supportedParams="q"/>
<tv-search available="yes" supportedParams="q,tvdbid,season,ep"/>
<movie-search available="yes" supportedParams="q,tmdbid,imdbid,year"/>
</searching>
<categories>
<category id="2000" name="Movies"><subcat id="2040" name="HD"/></category>
<category id="5000" name="TV"><subcat id="5040" name="HD"/></category>
</categories>
</caps>"""


def nzb(release):
    # The simulated daemon checks exact upload bytes before responding.
    root = XML.Element("nzb", {"xmlns": "http://www.newzbin.com/DTD/2003/nzb"})
    head = XML.SubElement(root, "head")
    XML.SubElement(head, "meta", {"type": "title"}).text = release["title"]
    file = XML.SubElement(
        root,
        "file",
        {
            "poster": "Synthetic Fixture",
            "date": "1577836800",
            "subject": f'"{release["title"]}.mkv" yEnc (1/1)',
        },
    )
    groups = XML.SubElement(file, "groups")
    XML.SubElement(groups, "group").text = "alt.binaries.example"
    segments = XML.SubElement(file, "segments")
    XML.SubElement(
        segments, "segment", {"bytes": "104857600", "number": "1"}
    ).text = "movie-1@fixture.invalid"
    return XML.tostring(root, encoding="utf-8", xml_declaration=True)


def bstring(value):
    return str(len(value)).encode() + b":" + value


def torrent_info(release):
    if source := release.get("source_files"):
        files = b"".join(
            b"d6:lengthi"
            + str(size).encode()
            + b"e4:pathl"
            + bstring(name.encode())
            + b"ee"
            for name, size in source
        )
        piece_length = 16384
        piece_count = (
            sum(size for _, size in source) + piece_length - 1
        ) // piece_length
        return (
            b"d5:filesl"
            + files
            + b"e4:name"
            + bstring(release["title"].encode())
            + b"12:piece lengthi16384e6:pieces"
            + bstring(b"A" * (20 * piece_count))
            + b"7:privatei1ee"
        )
    return (
        b"d6:lengthi104857600e4:name"
        + bstring(release["title"].encode())
        + b"12:piece lengthi16777216e6:pieces140:"
        + b"A" * 140
        + b"7:privatei1ee"
    )


def torrent_answer(release):
    files = [
        {
            "fuse_path": name,
            "size": size,
            **release.get("file_metadata", {}).get(name, {}),
        }
        for name, size in release["files"]
    ]
    if "hold" not in release:
        return {"files": files}
    tv = release["app"] == "sonarr"
    return {
        "hash": hashlib.sha1(torrent_info(release)).hexdigest(),
        "type": "tv" if tv else "movie",
        "title": "Synthetic Series" if tv else "Synthetic Film",
        "already_present": False,
        "decision": "added",
        "files": files,
    }


def readiness_outcome(release, target):
    """Simulate the offset-zero check only for an exact physical mapping."""
    answer = torrent_answer(release)
    for file in answer["files"]:
        expected = {
            "hash": answer["hash"],
            "file_index": file["file_index"],
            "size": file["size"],
            "fuse_path": file["fuse_path"],
        }
        if (
            target == expected
            and type(target["file_index"]) is int
            and type(target["size"]) is int
        ):
            if release["hold"] and file == answer["files"][-1]:
                return "unavailable"
            return "sampled"
    return "mismatch"


def torrent(release):
    return (
        b"d8:announce"
        + bstring((ROOT + "/unused").encode())
        + b"4:info"
        + torrent_info(release)
        + b"e"
    )


def rss(protocol, args, release):
    namespace = "http://www.newznab.com/DTD/2010/feeds/attributes/"
    prefix = "newznab"
    if protocol == "torrent":
        namespace = "http://torznab.com/schemas/2015/feed"
        prefix = "torznab"
    root = XML.Element("rss", {"version": "2.0", "xmlns:" + prefix: namespace})
    channel = XML.SubElement(root, "channel")
    for tag, value in (
        ("title", "Synthetic indexer"),
        ("link", ROOT),
        ("description", "Fixture"),
    ):
        XML.SubElement(channel, tag).text = value
    XML.SubElement(channel, prefix + ":response", {"offset": "0", "total": "0"})
    if not release or release["protocol"] != protocol:
        return XML.tostring(root, encoding="utf-8")
    categories = args.get("cat", [""])[0].split(",")
    category = "5040" if release["app"] == "sonarr" else "2040"
    if categories != [""] and category not in categories:
        return XML.tostring(root, encoding="utf-8")
    channel[-1].set("total", "1")
    item = XML.SubElement(channel, "item")
    url = f"{ROOT}/download/{protocol}/{release['key']}"
    for tag, value in (
        ("title", release["title"]),
        ("guid", url),
        ("link", url),
        ("pubDate", formatdate(usegmt=True)),
        ("category", category),
    ):
        XML.SubElement(item, tag).text = value
    mime = "application/x-bittorrent" if protocol == "torrent" else "application/x-nzb"
    XML.SubElement(
        item, "enclosure", {"url": url, "length": "1048576000", "type": mime}
    )
    attributes = {
        "category": category,
        "size": "1048576000",
        "seeders": "10",
        "peers": "10",
        **(
            {"tvdbid": "900001"} if release["app"] == "sonarr" else {"tmdbid": "900002"}
        ),
    }
    for key, value in attributes.items():
        XML.SubElement(item, prefix + ":attr", {"name": key, "value": value})
    return XML.tostring(root, encoding="utf-8")


def probe_released(app, timeout=120):
    # Retry-only hold. The ordinary integration fixture has no gate.
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if (FIXTURES / f"resume-{app}").exists():
            return True
        time.sleep(0.1)
    return False


class Upstream(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send(self, code, body=b"", content_type="application/json", headers=None):
        self.send_response(code)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.end_headers()
        self.wfile.write(body)

    def json(self, code, value):
        self.send(code, json.dumps(value).encode())

    def release(self):
        return json.loads((FIXTURES / "release.json").read_text())

    def authorized(self):
        token = (FIXTURES / "flodni-token").read_text().strip()
        if self.headers.get("Authorization") == "Bearer " + token:
            return True
        self.send(403)
        return False

    def do_GET(self):
        path = urlsplit(self.path)
        args = parse_qs(path.query)
        if path.path in ("/torrent/api", "/nzb/api"):
            if args.get("t") == ["caps"]:
                self.send(200, CAPS, "application/xml")
            else:
                self.send(
                    200,
                    rss(path.path.split("/")[1], args, self.release()),
                    "application/xml",
                )
        elif path.path.startswith("/download/"):
            _, _, protocol, key = path.path.split("/")
            release = self.release()
            if key != release.get("key") or protocol != release["protocol"]:
                self.send(404)
                return
            data, mime, extension = (
                (torrent(release), "application/x-bittorrent", "torrent")
                if protocol == "torrent"
                else (nzb(release), "application/x-nzb", "nzb")
            )
            self.send(
                200,
                data,
                mime,
                {
                    "Content-Disposition": f'attachment; filename="{release["title"]}.{extension}"',
                },
            )
        elif path.path == "/api/library/nzb/status":
            if not self.authorized():
                return
            self.json(
                200,
                {
                    "enabled": True,
                    "ready": True,
                    "degraded": False,
                    "connections": 4,
                    "catalog": {
                        "used_bytes": 1,
                        "limit_bytes": 128,
                        "releases": 1,
                        "invalid": 0,
                    },
                },
            )
        else:
            self.send(404)

    def do_POST(self):
        if not self.authorized():
            return
        read = self.rfile.read(int(self.headers["Content-Length"]))
        release = self.release()
        if self.path == "/api/library/nzb" and read == nzb(release):
            if release.get("pause_probe") and not probe_released(release["app"]):
                self.send(504)
                return
            if release.get("reject"):
                self.send(422, headers={"X-Flodni-NZB-Reason": "archive_compression"})
                return
            self.json(
                201,
                {
                    "id": hashlib.sha256(read).hexdigest(),
                    "files": [
                        {"path": name, "size": size} for name, size in release["files"]
                    ],
                },
            )
        elif self.path == "/api/library/add" and release["protocol"] == "torrent":
            payload = json.loads(read)
            trackers = parse_qs(urlsplit(payload["magnet"]).query).get("tr", [])
            if payload["torrent_file"] != base64.b64encode(torrent(release)).decode():
                print("Fixture refused changed torrent metainfo", flush=True)
                self.send(400)
                return
            if trackers != [ROOT + "/unused"]:
                print("Fixture refused changed torrent trackers", flush=True)
                self.send(400)
                return
            if (
                payload.get("type")
                != {"sonarr": "tv", "radarr": "movie"}[release["app"]]
            ):
                print("Fixture refused a mismatched library type", flush=True)
                self.send(400)
                return
            if release["app"] == "sonarr" and (
                payload.get("season") != 1 or "episode" in payload
            ):
                print(
                    "Fixture refused inconsistent season pack grab history", flush=True
                )
                self.send(400)
                return
            answer = torrent_answer(release)
            if "hold" in release and payload.get("hash") != answer["hash"]:
                self.send(400)
                return
            self.json(200, answer)
        elif self.path == "/api/library/readiness" and "hold" in release:
            target = json.loads(read)
            outcome = readiness_outcome(release, target)
            if outcome != "mismatch":
                print(
                    f"{release['app']} header {target['file_index']} {outcome}",
                    flush=True,
                )
            self.json(200, {"outcome": outcome})
        else:
            self.send(404)


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 9080), Upstream).serve_forever()
