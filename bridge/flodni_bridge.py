#!/usr/bin/env python3
"""A qBittorrent Web API for Radarr and Sonarr that streams instead of downloading.

Radarr and Sonarr add a grab to the "Cloud" download client as to qBittorrent. The bridge
files the torrent into Flodni, which presents its video as a virtual file under
/cloud/virtual, and reports the torrent complete with a folder of symlinks to those files.
The import script (cloud-import) then places the symlink in the library instead of a copy.

Nothing is downloaded here: Flodni fetches pieces only when a file is read. The bridge
keeps its own list of torrents; removing one from Radarr removes only its symlinks, never
the Flodni entry that the library link points at.

When enabled, /api accepts SABnzbd file submissions from the same applications.
The NZB goes to Flodni for probing. Only the job record and staging links remain.
"""

import base64
import contextlib
import email.parser
import email.policy
import errno
import fcntl
import hashlib
import http.client
import ipaddress
import json
import math
import os
import queue
import re
import secrets
import signal
import socket
import socketserver
import stat
import struct
import sys
import threading
import time
import unicodedata
import urllib.error
import urllib.parse
import urllib.request
import uuid
from collections import Counter, deque
from datetime import UTC, date, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from itertools import islice
from pathlib import Path
from typing import ClassVar

FLODNI_URL = os.environ.get("FLODNI_URL", "http://flodni:9080")
GOSTORM_URL = os.environ.get("GOSTORM_URL", "http://flodni:8090")

# An optional bearer token for Flodni and GoStorm, loaded from a secret file.
FLODNI_TOKEN_FILE = Path(
    os.environ.get("FLODNI_TOKEN_FILE", "/run/secrets/flodni-token")
)


def flodni_auth():
    try:
        token = FLODNI_TOKEN_FILE.read_text().strip()
    except OSError:
        return {}
    return {"Authorization": "Bearer " + token} if token else {}


APPS = {
    "radarr": os.environ.get("RADARR_URL", "http://radarr:7878"),
    "sonarr": os.environ.get("SONARR_URL", "http://sonarr:8989"),
}
KEY_DIR = Path(os.environ.get("KEY_DIR", "/run/secrets"))
STATE_DIR = Path(os.environ.get("STATE_DIR", "/state"))
# Where the symlink folders live, as Radarr and Sonarr see the path too.
LINK_ROOT_RAW = os.environ.get("LINK_ROOT", "/media/cloud-downloads")
CLOUD_ROOT_RAW = os.environ.get("CLOUD_ROOT", "/cloud/virtual")
LINK_ROOT = Path(LINK_ROOT_RAW)
CLOUD_ROOT = CLOUD_ROOT_RAW.rstrip("/")
PORT = os.environ.get("PORT", "8080")
TORRENT_READINESS = os.environ.get("BRIDGE_TORRENT_READINESS", "0")
TORRENT_FAIRNESS = os.environ.get("BRIDGE_TORRENT_FAIRNESS", "0")
# Category -> the application that grabs into it.
CATEGORIES = {"radarr-cloud": "radarr", "sonarr-cloud": "sonarr"}
USENET_CATEGORIES = ("radarr-usenet", "sonarr-usenet")
# Radarr and Sonarr write the grab to their history just after the add returns.
HISTORY_WAIT = 120
FILING_WORKERS = 4
FILING_CAPACITY = 8  # Includes jobs already running, even if their rows were removed.
LIBRARY_BODY_LIMIT = 1024 * 1024
WEBAPI_VERSION = "2.11.2"
APP_VERSION = "v5.0.0"


def log(message):
    with contextlib.suppress(OSError, ValueError):
        print(time.strftime("%Y-%m-%d %H:%M:%S"), message, flush=True)


# --- torrent files --------------------------------------------------------------------


def bdecode(data, i=0, *, spans=None, depth=0):
    """Decode one bencoded value at i; return (value, end). Byte strings stay bytes."""
    if depth > 256 or i >= len(data):
        raise ValueError("invalid bencoded value")
    c = data[i : i + 1]
    if c == b"i":
        end = data.index(b"e", i)
        value = data[i + 1 : end]
        if not re.fullmatch(rb"0|-?[1-9][0-9]*", value):
            raise ValueError("invalid bencoded integer")
        return int(value), end + 1
    if c == b"l":
        i, items = i + 1, []
        while data[i : i + 1] != b"e":
            value, i = bdecode(data, i, depth=depth + 1)
            items.append(value)
        return items, i + 1
    if c == b"d":
        i, items = i + 1, {}
        while data[i : i + 1] != b"e":
            key, start = bdecode(data, i, depth=depth + 1)
            if not isinstance(key, bytes) or key in items:
                raise ValueError("invalid or duplicate bencoded dictionary key")
            items[key], i = bdecode(data, start, depth=depth + 1)
            if spans is not None:
                spans[key] = (start, i)
        return items, i + 1
    if not b"0" <= c <= b"9":
        raise ValueError("invalid bencoded value")
    colon = data.index(b":", i)
    length = data[i:colon]
    if not re.fullmatch(rb"0|[1-9][0-9]*", length):
        raise ValueError("invalid bencoded string length")
    start = colon + 1
    end = start + int(length)
    if end > len(data):
        raise ValueError("truncated bencoded string")
    return data[start:end], end


def read_torrent(data):
    """Return validated metainfo and its identity without re-encoding the info bytes."""
    spans = {}
    top, end = bdecode(data, spans=spans)
    if end != len(data) or not isinstance(top, dict):
        raise ValueError("invalid torrent metainfo")
    info = top.get(b"info")
    if not isinstance(info, dict):
        raise ValueError("torrent has no info dictionary")  # noqa: TRY004
    privacy = info.get(b"private")
    if privacy not in (None, 0, 1):
        raise ValueError("invalid torrent private flag")
    name = info.get(b"name", b"")
    announce = top.get(b"announce", b"")
    tiers = top.get(b"announce-list", [])
    if (
        not isinstance(name, bytes)
        or not isinstance(announce, bytes)
        or not isinstance(tiers, list)
    ):
        raise ValueError("invalid torrent name or announce fields")  # noqa: TRY004
    tracker_bytes = [announce] if announce else []
    for tier in tiers:
        if not isinstance(tier, list) or not all(isinstance(t, bytes) for t in tier):
            raise ValueError("invalid torrent announce list")
        tracker_bytes.extend(tier)
    trackers = [t.decode() for t in dict.fromkeys(tracker_bytes)]
    start, end = spans[b"info"]
    info_hash = hashlib.sha1(data[start:end]).hexdigest()
    return info_hash, info, trackers, privacy


def torrent_metadata(data):
    """Return the identity and the private flag, preserving an absent flag as None."""
    info_hash, info, trackers, privacy = read_torrent(data)
    return info_hash, info.get(b"name", b"").decode(errors="replace"), trackers, privacy


SOURCE_EPISODES = re.compile(
    r"(?<![a-z0-9])s([0-9]{1,2})e([0-9]{1,3})((?:e[0-9]{1,3})*)(?![a-z0-9])",
    re.IGNORECASE | re.ASCII,
)
# The daemon accepts an optional separator and does not require a leading
# boundary. A competing daemon marker can change which episode was filed.
DAEMON_EPISODE_TAG = re.compile(r"[Ss][0-9]+[ ._-]?[Ee][0-9]+")
OTHER_EPISODE_TOKEN = re.compile(
    r"(?<![a-z0-9])(?:e[0-9]{1,3}|[0-9]{1,2}x[0-9]{1,3})(?![a-z0-9])",
    re.IGNORECASE | re.ASCII,
)
FUSE_EPISODE = re.compile(
    r"(?P<stem>.+_S(?P<season>[0-9]{2})E(?P<episode>[0-9]{2,3}))"
    r"(?P<tail>_(?P<hash>[0-9a-f]{8})\.mkv)"
)


def source_episode_numbers(name):
    matches = list(SOURCE_EPISODES.finditer(name))
    if len(matches) != 1:
        return None
    match = matches[0]
    daemon_tags = list(DAEMON_EPISODE_TAG.finditer(name))
    if len(daemon_tags) != 1 or daemon_tags[0].span() != (
        match.start(),
        match.start(3),
    ):
        return None
    if OTHER_EPISODE_TOKEN.search(name) or re.match(
        r"[ \t]*[-–—][ \t]*[eE]?[0-9]", name[match.end() :]
    ):
        return None
    first = int(match[2])
    extra = tuple(int(value) for value in re.findall(r"[0-9]+", match[3]))
    if first < 1 or any(
        number != first + offset for offset, number in enumerate(extra, 1)
    ):
        return None
    return int(match[1]), first, extra


def torrent_file_entries(info):
    # Hybrid torrents can have two independent file manifests. Use the v1
    # manifest only when it is the sole source of file identity.
    if b"file tree" in info or b"meta version" in info:
        return []
    files = info.get(b"files")
    if files is None:
        name = info.get(b"name", b"")
        if info.get(b"name.utf-8", name) != name:
            return []
        files = [{b"path": [name], b"length": info.get(b"length")}]
    elif not isinstance(files, list) or b"length" in info:
        return []
    return files


def torrent_basename(file):
    if not isinstance(file, dict):
        return None
    path = file.get(b"path")
    size = file.get(b"length")
    if (
        type(size) is not int
        or size < 0
        or not isinstance(path, list)
        or not path
        or file.get(b"path.utf-8", path) != path
        or any(
            not isinstance(part, bytes)
            or part in (b"", b".", b"..")
            or any(char in part for char in (b"/", b"\\", b"\x00"))
            for part in path
        )
    ):
        return None
    return path[-1]


VIDEO_SUFFIXES = (".mkv", ".mp4", ".avi", ".mov", ".m4v")


def torrent_movie_filename(info):
    # Core selects the file. Only report a filename when there is no choice.
    if info is None:
        return None
    files = torrent_file_entries(info)
    if len(files) > 1024:
        return None
    video = None
    for file in files:
        raw = torrent_basename(file)
        if raw is None or len(raw) > 512:
            return None
        try:
            name = raw.decode()
        except UnicodeDecodeError:
            return None
        if name.lower().endswith(VIDEO_SUFFIXES):
            if video is not None or not file[b"length"]:
                return None
            video = name
    return video


def torrent_episode_sources(info):
    candidates = {}
    unknown_sizes = set()
    for file in torrent_file_entries(info):
        raw = torrent_basename(file)
        if raw is None:
            return {}, set()
        size = file[b"length"]
        try:
            name = raw.decode()
        except UnicodeDecodeError:
            unknown_sizes.add(size)
            continue
        if not name.lower().endswith(VIDEO_SUFFIXES):
            continue
        episode = source_episode_numbers(name)
        if episode is None:
            # The daemon can name this file from its immediate directory or
            # scene number. It could be the same-sized file the daemon filed.
            unknown_sizes.add(size)
            continue
        season, first, extra = episode
        candidates.setdefault((season, first, size), []).append(extra)
    return candidates, unknown_sizes


def episode_link_name(stub, extra):
    suffix = "".join(f"E{episode:02d}" for episode in extra)
    return stub["stem"] + suffix + stub["tail"]


def torrent_episode_aliases(info, files, info_hash):
    candidates, unknown_sizes = torrent_episode_sources(info)
    if not candidates:
        return {}
    paths = [Path(file["fuse_path"]) for file in files]
    names = {path.name for path in paths}
    aliases = {}
    episodes = [(file.get("season"), file.get("episode")) for file in files]
    counts = Counter(
        (season, first)
        for season, first in episodes
        if type(season) is int and type(first) is int
    )
    for path, file, (season, first) in zip(paths, files, episodes, strict=True):
        size = file.get("size")
        if (
            path.parts[:1] != ("tv",)
            or type(season) is not int
            or type(first) is not int
            or type(size) is not int
            or size <= 0
            or size in unknown_sizes
            or counts[(season, first)] != 1
        ):
            continue
        matches = candidates.get((season, first, size), [])
        if len(matches) != 1 or not matches[0]:
            continue
        extra = matches[0]
        stub = FUSE_EPISODE.fullmatch(path.name)
        if (
            not stub
            or source_episode_numbers(path.name) != (season, first, ())
            or stub["hash"] != info_hash[:8]
            or any((season, episode) in counts for episode in extra)
        ):
            continue
        name = episode_link_name(stub, extra)
        if name not in names and len(os.fsencode(name)) <= 255:
            aliases[path.name] = name
    return aliases


READINESS_FILE_LIMIT = 128
READINESS_HEADER_BYTES = 4096


def _mapped_video(file, kind, info_hash, season, episode):
    """Return one physical mapping key for a canonical Core virtual path."""
    path = file.get("fuse_path")
    if not isinstance(path, str) or len(path) > 1024 or not path.isprintable():
        return None
    parts = path.split("/")
    if any(not p or p in (".", "..") or len(p.encode()) > 255 for p in parts):
        return None
    if kind == "movie":
        if "season" in file or "episode" in file:
            return None
        if re.fullmatch(
            r"movies/[A-Za-z0-9._-]+_(?:1080|2160)p(?:_DV|_HDR)?"
            r"(?:_Atmos|_5\.1)?(?:_REMUX)?_" + info_hash[-8:] + r"\.mkv",
            path,
        ):
            return "movies", "movie"
        return None

    # Core omits season zero and uses the hash prefix for TV, the tail for movies.
    s, e = file.get("season", 0), file.get("episode")
    if (
        len(parts) != 4
        or parts[0] != "tv"
        or type(s) is not int
        or not 0 <= s < 2**63
        or type(e) is not int
        or not 0 < e < 2**63
        or (season is not None and (type(season) is not int or season != s))
        or (episode is not None and (type(episode) is not int or episode != e))
    ):
        return None
    show = re.sub(r" \([0-9]{4}\)$", "", parts[1])
    if (
        not show
        or show.startswith(".")
        or re.search(r"""[<>:"/\\|?*'&\s]""", show)
        or parts[2] != f"Season.{s:02d}"
        or parts[3] != f"{show}_S{s:02d}E{e:02d}_{info_hash[:8]}.mkv"
    ):
        return None
    return parts[1], (s, e)


def torrent_readiness(job, answer, *, season=None, episode=None, read_header=None):
    """Check the raw add response. Only synthetic tests supply a header reader."""
    if not isinstance(job, dict) or not isinstance(answer, dict):
        return "inconclusive_identity"
    info_hash = job.get("hash")
    kind = answer.get("type")
    if (
        not isinstance(info_hash, str)
        or not re.fullmatch("[0-9a-f]{40}", info_hash)
        or answer.get("hash") != info_hash
        or (job.get("category"), kind)
        not in (("sonarr-cloud", "tv"), ("radarr-cloud", "movie"))
    ):
        return "inconclusive_identity"
    files = answer.get("files")
    if (
        not isinstance(files, list)
        or not files
        or answer.get("dry_run", False) is not False
        or answer.get("skipped", []) != []
        or answer.get("decision", "added")
        not in ("added", "already_present", "replaced")
    ):
        return "inconclusive_manifest"
    if len(files) > READINESS_FILE_LIMIT:
        return "inconclusive_limit"

    # Validate every entry before sampling any. Aliases never add a physical file.
    selected, mappings = {}, set()
    folder = None
    for file in files:
        if not isinstance(file, dict):
            return "inconclusive_manifest"
        index, size = file.get("file_index"), file.get("size")
        video = _mapped_video(file, kind, info_hash, season, episode)
        if video is None:
            return "inconclusive_manifest"
        parent, mapping = video
        if (
            type(index) is not int
            or not 0 < index < 2**63
            or index in selected
            or type(size) is not int
            or not 0 < size < 2**63
            or (folder is not None and parent != folder)
            or mapping in mappings
        ):
            return "inconclusive_manifest"
        folder = parent
        selected[index] = size
        mappings.add(mapping)
    if read_header is None:
        return "mapped_unread"
    for index, size in selected.items():
        limit = min(size, READINESS_HEADER_BYTES)
        try:
            observed_size, data = read_header(index, size, 0, limit)
        except TimeoutError:
            return "inconclusive_timeout"
        except Exception:  # noqa: BLE001 - never expose reader errors
            return "inconclusive_unavailable"
        if type(observed_size) is not int or observed_size != size:
            return "inconclusive_size"
        if not isinstance(data, bytes) or len(data) > limit:
            return "inconclusive_unavailable"
        if not data:
            return "inconclusive_empty"
        if len(data) < limit:
            return "inconclusive_short"
    return "sampled"


def torrent_identity(data):
    """Return (info hash, name, trackers) of a .torrent file."""
    info_hash, name, trackers, _ = torrent_metadata(data)
    return info_hash, name, trackers


def magnet_identity(magnet):
    """Return the same lowercase hex identity and display name used for filing."""
    info_hash, name, _ = normalize_magnet(magnet)
    return info_hash, name


def normalize_magnet(magnet):
    """Validate all identities before claiming a job. Leave tracker bytes alone."""
    if not magnet.startswith("magnet:?") or re.search(r"[\x00-\x1f\x7f]", magnet):
        raise ValueError("only magnets are accepted as URLs")
    query, fragment, suffix = magnet[8:].partition("#")
    fields = query.split("&")
    info_hash = None
    supplementary = None
    literal = False
    for index, field in enumerate(fields):
        # GoStorm turns &amp; into & before parsing. Check both interpretations.
        escaped = index > 0 and field.startswith("amp;")
        if escaped:
            field = field[4:]
        key, _, value = field.partition("=")
        if urllib.parse.unquote_plus(key).lower() != "xt":
            lower = field.lower()
            if "xt=urn:btih:" in lower or "xt=urn:btmh:" in lower:
                raise ValueError("ambiguous magnet identity")
            continue
        # GoStorm uses the first BTIH. Keep a hybrid's supplementary v2 hash
        # unchanged, checking only its format and agreement with any repeats.
        if (
            literal
            and key == "xt"
            and re.fullmatch(r"urn:btmh:1220[0-9a-fA-F]{64}", value)
        ):
            if supplementary is not None and supplementary != value.lower():
                raise ValueError("conflicting v2 hashes")
            supplementary = value.lower()
            continue
        if key != "xt" or not re.fullmatch(
            r"urn:btih:([0-9a-f]{40}|[a-z2-7]{32})", value, re.ASCII | re.IGNORECASE
        ):
            raise ValueError("invalid magnet identity")
        candidate = value[9:].lower()
        if len(candidate) == 32:
            candidate = base64.b32decode(candidate.upper()).hex()
        if info_hash is not None and candidate != info_hash:
            raise ValueError("conflicting magnet identities")
        info_hash = candidate
        literal |= not escaped
        fields[index] = ("amp;" if escaped else "") + "xt=urn:btih:" + info_hash
    if not literal:
        raise ValueError("magnet has no BitTorrent v1 info hash")
    name = urllib.parse.parse_qs(query.replace("&amp;", "&")).get("dn", [""])[0]
    return info_hash, name, "magnet:?" + "&".join(fields) + fragment + suffix


# Optional, operator-supplied public trackers. Only a verified public torrent
# file may be scraped or have these trackers appended.
PUBLIC_TRACKERS = tuple(
    dict.fromkeys(
        tracker.strip()
        for tracker in os.environ.get("BRIDGE_PUBLIC_TRACKERS", "").splitlines()
        if tracker.strip()
    )
)
# An answering open tracker must report this many seeders for a public grab.
MIN_PUBLIC_SEEDERS = 5
# A public swarm that cannot send the metadata in this long is dead; the app moves on
# to its next release sooner. Private releases keep the full wait.
PUBLIC_METADATA_WAIT = 90
METADATA_WAIT = 300


def scrape_udp(tracker, info_hash, timeout=3, tries=2):
    """Seeders one UDP tracker reports for a torrent (BEP 15)."""
    parts = urllib.parse.urlsplit(tracker)
    if parts.scheme != "udp" or not parts.hostname or parts.port is None:
        raise ValueError("not a UDP tracker")
    address = socket.getaddrinfo(
        parts.hostname, parts.port, socket.AF_INET, socket.SOCK_DGRAM
    )[0][4]
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
        sock.settimeout(timeout)

        def exchange(packet, size, tx):
            for _ in range(tries):
                sock.sendto(packet, address)
                try:
                    data = sock.recvfrom(size)[0]
                except TimeoutError:
                    continue
                if struct.unpack(">II", data[:8]) == (0 if size == 16 else 2, tx):
                    return data
            raise TimeoutError("no response from tracker")

        tx = secrets.randbits(32)
        connection = struct.unpack(
            ">Q", exchange(struct.pack(">QII", 0x41727101980, 0, tx), 16, tx)[8:16]
        )[0]
        tx = secrets.randbits(32)
        data = exchange(
            struct.pack(">QII", connection, 2, tx) + bytes.fromhex(info_hash), 20, tx
        )
        return struct.unpack(">I", data[8:12])[0]


def public_seeders(info_hash, trackers=None, scrape=None):
    """The best seeder count the open trackers report, or None if none answered."""
    scrape = scrape or scrape_udp
    best = None
    for tracker in PUBLIC_TRACKERS if trackers is None else trackers:
        try:
            seeders = scrape(tracker, info_hash)
        except (OSError, ValueError, struct.error):
            continue
        best = seeders if best is None else max(best, seeders)
    return best


def with_public_trackers(magnet):
    """A public magnet with the open trackers it does not name yet."""
    named = set(
        urllib.parse.parse_qs(urllib.parse.urlsplit(magnet).query).get("tr", [])
    )
    extra = [("tr", t) for t in PUBLIC_TRACKERS if t not in named]
    return magnet + ("&" + urllib.parse.urlencode(extra) if extra else "")


def own_trackers_magnet(info_hash, trackers, name):
    """A magnet naming only the torrent's own trackers.

    A private torrent may announce only to its own trackers (BEP 27). Only the
    name and tracker URLs are encoded. Flodni expects a literal "xt=urn:btih:".
    """
    query = [("dn", name)] + [("tr", t) for t in trackers]
    return f"magnet:?xt=urn:btih:{info_hash}&" + urllib.parse.urlencode(query)


# --- HTTP clients ---------------------------------------------------------------------


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


HTTP = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())


def request(
    url,
    data=None,
    headers=None,
    timeout=60,
    method=None,
    *,
    strict_json=False,
    object_pairs_hook=None,
):
    body = json.dumps(data).encode() if isinstance(data, (dict, list)) else data
    hdrs = (
        {"Content-Type": "application/json"} if isinstance(data, (dict, list)) else {}
    )
    req = urllib.request.Request(
        url, data=body, headers={**hdrs, **(headers or {})}, method=method
    )
    with HTTP.open(req, timeout=timeout) as response:
        raw = response.read()
    if strict_json:
        return json.loads(raw, object_pairs_hook=unique_fields)
    try:
        return json.loads(raw, object_pairs_hook=object_pairs_hook) if raw else None
    except ValueError:
        return raw


def app_get(app, path, *, timeout=60):
    key = (KEY_DIR / f"{app}-key").read_text().strip()
    url = APPS[app] + "/api/v3" + path
    headers = {"X-Api-Key": key}
    if app == "sonarr":
        return _history_json(urllib.request.Request(url, headers=headers), timeout)
    return request(url, headers=headers, timeout=timeout)


HISTORY_PAGE_SIZE = 250
HISTORY_TICKS_PER_SECOND = 10_000_000
HISTORY_BODY_LIMIT = 1024 * 1024
HISTORY_TIMEOUT = 5
HISTORY_RETRY_TIMEOUT = 2
HISTORY_RETRY_DELAY = 0.1
QUEUE_TIMEOUT = 2
QUEUE_MAX_AGE = 60
QUEUE_REASONS = {"importBlocked": "import_blocked", "importPending": "import_pending"}
HISTORY_EVENTS = {
    "grabbed": "grabbed",
    "downloadFolderImported": "imported",
    "downloadFailed": "failed",
}


def _history_result(outcome, grabbed=0, imported=0, failed=0):
    return {
        "outcome": outcome,
        "grabbed": grabbed,
        "imported": imported,
        "failed": failed,
    }


def _history_app(category, download_id, added_on, observed_at):
    if not isinstance(category, str) or not isinstance(download_id, str):
        return None
    if type(observed_at) not in (int, float) or not 0 < observed_at < float("inf"):
        return None
    if category in USENET_CATEGORIES and re.fullmatch("[0-9A-Fa-f]{32}", download_id):
        return category.removesuffix("-usenet")
    if (
        type(added_on) is int
        and 0 < added_on < observed_at
        and re.fullmatch("[0-9A-Fa-f]{40}", download_id)
    ):
        return CATEGORIES.get(category)
    return None


def _history_match(app, events):
    grabs, imports, failures = events["grabbed"], events["imported"], events["failed"]
    targets = {target for _, _, target in grabs}
    results = imports + failures
    completed = {target for _, _, target in results}
    # A second grab, repeated terminal event or interleaved attempts do not
    # establish which attempt completed. Page order alone proves nothing.
    if (
        not grabs
        or len(grabs) != len(targets)
        or (app == "radarr" and len(targets) != 1)
        or len(results) != len(completed)
        or not completed <= targets
    ):
        return "unknown", None
    last_stamp = max(stamp for stamp, _, _ in grabs)
    last_id = max(uid for _, uid, _ in grabs)
    if any(stamp < last_stamp or uid <= last_id for stamp, uid, _ in results):
        return "unknown", None
    if not results:
        outcome = "unknown"
    elif imports and failures:
        outcome = "mixed"
    elif completed != targets:
        outcome = "partial"
    else:
        outcome = "imported" if imports else "failed"
    # Ignored events are annotations, never terminal results. Multiple rows
    # for the same grabbed episode can contribute more than one event.
    return outcome, {
        "targets": len(targets),
        "imported": len(imports),
        "failed": len(failures),
        "ignored": sum(
            target in targets and stamp >= last_stamp and uid > last_id
            for stamp, uid, target in events["ignored"]
        ),
    }


def _complete_page(page):
    if not isinstance(page, dict) or not isinstance(page.get("records"), list):
        return None
    if any(
        type(page.get(key)) is not int for key in ("page", "pageSize", "totalRecords")
    ):
        return None
    if (
        page["page"] != 1
        or not 1 <= page["pageSize"] <= HISTORY_PAGE_SIZE
        or len(page["records"]) != page["totalRecords"]
        or page["totalRecords"] > page["pageSize"]
    ):
        return None
    return page["records"]


def _history_records(page):
    records = _complete_page(page)
    if records is None:
        return None
    unique = {}
    for row in records:
        if (
            not isinstance(row, dict)
            or type(row.get("id")) is not int
            or row["id"] <= 0
        ):
            return None
        previous = unique.setdefault(row["id"], row)
        # Equality alone conflates JSON numbers and booleans.
        if previous is not row and json.dumps(previous, sort_keys=True) != json.dumps(
            row, sort_keys=True
        ):
            return None
    return unique.values()


def _history_time(date):
    # Preserve all seven possible fractional digits in the client timestamp.
    # An event with second precision represents that whole second.
    match = isinstance(date, str) and re.fullmatch(
        r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\.([0-9]{1,7}))?(?:Z|\+00:00)",
        date,
    )
    if not match:
        raise ValueError("invalid history date")
    seconds = int(datetime.fromisoformat(match[1] + "Z").timestamp())
    digits = match[2] or ""
    return seconds * HISTORY_TICKS_PER_SECOND + int(digits.ljust(7, "0")), 10 ** (
        7 - len(digits)
    )


def classify_client_history(
    category,
    download_id,
    page,
    *,
    added_on=None,
    completion_on=None,
    observed_at,
    final=False,
    staged=True,
):
    """Return only aggregate evidence from one complete history response."""
    app = _history_app(category, download_id, added_on, observed_at)
    if not app:
        return _history_result("unknown")
    records = _history_records(page)
    if records is None:
        return _history_result("unavailable")
    target_key = "episodeId" if app == "sonarr" else "movieId"
    events = {name: [] for name in HISTORY_EVENTS.values()}
    events["ignored"] = []
    start = added_on * HISTORY_TICKS_PER_SECOND if category in CATEGORIES else None
    numerator, denominator = observed_at.as_integer_ratio()
    cutoff = numerator * HISTORY_TICKS_PER_SECOND // denominator
    # The final check can accept whole-second rows up to this boundary.
    # A reusable torrent hash still needs a grab before the exact cutoff.
    removal_end = (int(observed_at) + 1) * HISTORY_TICKS_PER_SECOND
    provisional = set()
    uncertain = False
    previous_grab = False
    admission_grabs = []
    for row in records:
        identifier, event_type = row.get("downloadId"), row.get("eventType")
        if (
            not isinstance(identifier, str)
            or not re.fullmatch("[0-9A-Fa-f]+", identifier)
            or len(identifier) != len(download_id)
            or not isinstance(event_type, str)
            or not event_type
        ):
            return _history_result("unavailable")
        ignored = event_type == "downloadIgnored"
        if identifier.lower() != download_id.lower() or (
            not ignored and event_type not in HISTORY_EVENTS
        ):
            continue
        target = row.get(target_key)
        if type(target) is not int or target < 1:
            if ignored:
                continue
            return _history_result("unavailable")
        try:
            stamp, precision = _history_time(row.get("date"))
        except ValueError:
            if ignored:
                continue
            return _history_result("unavailable")
        if ignored:
            # An optional annotation cannot override a terminal result or
            # use the extra second reserved for final removal checks.
            if stamp + precision <= cutoff and (
                start is None or stamp >= start + HISTORY_TICKS_PER_SECOND
            ):
                events["ignored"].append((stamp, row["id"], target))
            continue
        if start is not None and stamp < start:
            if event_type == "grabbed":
                previous_grab = True
            continue
        if stamp + precision > cutoff:
            if (
                not final
                or precision != HISTORY_TICKS_PER_SECOND
                or stamp >= removal_end
                or (start is not None and event_type == "grabbed")
            ):
                uncertain = True
                continue
            provisional.add(row["id"])
        if event_type == "downloadFolderImported" and (
            not staged
            or (
                start is not None
                and (
                    type(completion_on) is not int
                    or not added_on <= completion_on < observed_at
                    or stamp // HISTORY_TICKS_PER_SECOND < completion_on
                )
            )
        ):
            uncertain = True
            continue
        event = (stamp, row["id"], target)
        if start is not None and stamp < start + HISTORY_TICKS_PER_SECOND:
            if event_type == "grabbed":
                admission_grabs.append(event)
            else:
                uncertain = True
            continue
        events[HISTORY_EVENTS[event_type]].append(event)

    # A grab timestamped in the admission second may predate this job.
    # Only a complete, uncontested import strictly after staging can resolve it.
    if admission_grabs:
        candidate = {**events, "grabbed": events["grabbed"] + admission_grabs}
        if (
            not uncertain
            and not previous_grab
            and _history_match(app, candidate)[0] == "imported"
            and all(
                stamp // HISTORY_TICKS_PER_SECOND > completion_on
                for stamp, _, _ in events["imported"]
            )
        ):
            events = candidate
        else:
            events["imported"] = []
            uncertain = True
    outcome, evidence = ("unknown", None) if uncertain else _history_match(app, events)
    if outcome == "unknown" and provisional:
        for name, rows in events.items():
            events[name] = [event for event in rows if event[1] not in provisional]
    result = _history_result(
        outcome, **{name: len(events[name]) for name in HISTORY_EVENTS.values()}
    )
    if staged and not final and evidence is not None:
        result["import_evidence"] = evidence
    return result


def _history_object(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ValueError("duplicate history field")
    return obj


def _invalid_history_constant(_value):
    raise ValueError("invalid JSON constant")


def _bounded_body(response, deadline, limit):
    # A socket timeout alone allows a slow feed to hold a worker.
    # read1 returns after at most one buffered read of the response body.
    raw = bytearray()
    while len(raw) <= limit:
        if time.monotonic() >= deadline:
            raise TimeoutError
        chunk = response.read1(min(65536, limit + 1 - len(raw)))
        if not chunk:
            if time.monotonic() >= deadline:
                raise TimeoutError
            return raw
        raw.extend(chunk)
    raise ValueError("response too large")


def _history_json(req, timeout):
    deadline = time.monotonic() + timeout
    with HTTP.open(req, timeout=timeout) as response:
        if response.status != 200:
            raise ValueError("unexpected client response")
        lengths = [
            v for k, v in response.headers.items() if k.lower() == "content-length"
        ]
        if lengths and (
            len(lengths) != 1
            or response.headers.get("Transfer-Encoding") is not None
            or not re.fullmatch("[0-9]+", lengths[0])
            or int(lengths[0]) > HISTORY_BODY_LIMIT
        ):
            raise ValueError("invalid client response length")
        raw = _bounded_body(response, deadline, HISTORY_BODY_LIMIT)
        if lengths and int(lengths[0]) != len(raw):
            raise ValueError("incomplete client response")
    return json.loads(
        raw,
        object_pairs_hook=_history_object,
        parse_constant=_invalid_history_constant,
    )


def _final_history_json(req, retry_wait):
    # Retry only this read. Share the extra two seconds with backoff and
    # any overrun of the first socket read, without moving the job cutoff.
    deadline = time.monotonic() + HISTORY_TIMEOUT + HISTORY_RETRY_TIMEOUT
    try:
        return _history_json(req, HISTORY_TIMEOUT)
    except urllib.error.URLError as error:
        if not isinstance(error.reason, TimeoutError):
            raise
    except TimeoutError:
        pass
    remaining = deadline - time.monotonic()
    if remaining <= HISTORY_RETRY_DELAY or retry_wait(HISTORY_RETRY_DELAY):
        raise TimeoutError
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError
    return _history_json(req, min(remaining, HISTORY_RETRY_TIMEOUT))


def _queue_reason(app, key, download_id, history, targets, admission):
    # The validated history has one grab per target and no terminal result.
    # Require the entire grab group, including any earlier uses of this ID,
    # to belong to the current job before asking for the live queue.
    if type(admission) is not int or admission < 1:
        return None
    target = "episodeId" if app == "sonarr" else "movieId"
    grabs = [
        row
        for row in history["records"]
        if row["eventType"] == "grabbed"
        and row["downloadId"].lower() == download_id.lower()
    ]
    if len(grabs) != targets:
        return None
    stamps = {_history_time(row["date"]) for row in grabs}
    if any(stamp < admission * HISTORY_TICKS_PER_SECOND for stamp, _ in stamps):
        return None
    remaining = {row[target] for row in grabs}
    req = urllib.request.Request(
        APPS[app].rstrip("/") + f"/api/v3/queue?page=1&pageSize={HISTORY_PAGE_SIZE}",
        headers={"X-Api-Key": key},
    )
    records = _complete_page(_history_json(req, QUEUE_TIMEOUT))
    if not records:
        return None
    # Sonarr expands a download into one queue row per episode. All rows
    # share the timestamp of one grab, even if the other grabs differ.
    match = None
    seen = set()
    other_target = "movieId" if app == "sonarr" else "episodeId"
    for row in records:
        if (
            not isinstance(row, dict)
            or type(row.get("id")) is not int
            or row["id"] < 1
            or row["id"] in seen
        ):
            return None
        seen.add(row["id"])
        identifier = row.get("downloadId")
        # A pending release has a queue row before any download is tracked.
        # It still participates in the page and duplicate ID checks.
        if row.get("status") in ("delay", "downloadClientUnavailable", "fallback"):
            if (
                identifier is None
                and row.get("trackedDownloadState") is None
                and row.get("trackedDownloadStatus") is None
            ):
                continue
            return None
        if not isinstance(identifier, str) or not identifier.strip():
            return None
        if identifier.lower() != download_id.lower():
            continue
        uid = row.get(target)
        state = row.get("trackedDownloadState")
        if (
            type(uid) is not int
            or uid not in remaining
            or row.get(other_target) is not None
            or row.get("episodeIds") is not None
            or row.get("status") != "completed"
            or not isinstance(state, str)
            or state not in QUEUE_REASONS
        ):
            return None
        added = _history_time(row.get("added"))
        if added not in stamps or (match and match != (added, state)):
            return None
        remaining.remove(uid)
        match = added, state
    return QUEUE_REASONS[match[1]] if match and not remaining else None


def client_history(
    category,
    download_id,
    *,
    added_on=None,
    completion_on=None,
    observed_at=None,
    final=False,
    staged=True,
    retry_wait=None,
    queue_admission=None,
):
    """Read one bounded history page, with an optional final timeout retry."""
    if observed_at is None:
        observed_at = time.time()
    app = _history_app(category, download_id, added_on, observed_at)
    if not app:
        return _history_result("unknown")
    query = urllib.parse.urlencode(
        {
            "downloadId": download_id.upper()
            if category in CATEGORIES
            else download_id.lower(),
            "page": 1,
            "pageSize": HISTORY_PAGE_SIZE,
        }
    )
    try:
        key = (KEY_DIR / f"{app}-key").read_text().strip()
        base = urllib.parse.urlsplit(APPS[app])
        if (
            not key
            or base.scheme not in ("http", "https")
            or not base.hostname
            or base.query
            or base.fragment
        ):
            return _history_result("unavailable")
        req = urllib.request.Request(
            APPS[app].rstrip("/") + "/api/v3/history?" + query,
            headers={"X-Api-Key": key},
        )
        page = (
            _final_history_json(req, retry_wait)
            if final and retry_wait is not None
            else _history_json(req, HISTORY_TIMEOUT)
        )
        result = classify_client_history(
            category,
            download_id,
            page,
            added_on=added_on,
            completion_on=completion_on,
            observed_at=observed_at,
            final=final,
            staged=staged,
        )
    except urllib.error.HTTPError as error:
        error.close()
        return _history_result("unavailable")
    except (
        OSError,
        ValueError,
        http.client.HTTPException,
        RecursionError,
        OverflowError,
    ):
        return _history_result("unavailable")

    if (
        queue_admission is not None
        and not final
        and staged
        and result["outcome"] == "unknown"
        and "import_evidence" in result
    ):
        try:
            reason = _queue_reason(
                app,
                key,
                download_id,
                page,
                result["import_evidence"]["targets"],
                queue_admission(),
            )
            if reason:
                result["queue_reason"] = reason
        except urllib.error.HTTPError as error:
            error.close()
        except (
            OSError,
            ValueError,
            http.client.HTTPException,
            RecursionError,
            OverflowError,
        ):
            pass  # Independent optional evidence. Retain the history result.
    return result


def _history_eligible(job, *, final=False):
    category = job.get("category")
    if category in USENET_CATEGORIES:
        return job.get("status") == "Completed" or (
            final and job.get("status") in ("Failed", "Paused")
        )
    if isinstance(category, str) and category in CATEGORIES:
        return job.get("state") == "stoppedUP" or (
            final and job.get("state") == "error"
        )
    return False


def import_clock():
    # Optional monotonic measurements must never affect journal publication.
    try:
        return time.perf_counter_ns()
    except (OSError, OverflowError):
        return None


class LiveJob(dict):
    """Live evidence travels with the exact attempt, never its serialized keys."""

    __slots__ = ("admission", "attempt", "confirmation", "staged")

    def __init__(self, row, previous=None):
        super().__init__(row)
        # Readiness can replace the pending row several times before staging.
        self.attempt = getattr(previous, "attempt", None)
        if previous is None:
            # Optional dashboard evidence must never prevent an admission.
            with contextlib.suppress(OSError):
                self.attempt = secrets.token_hex(16)
        self.admission = getattr(previous, "admission", None)
        self.staged = self.confirmation = None

    def observe(self, result):
        # Called under the observer lock, after checking cancellation. A later
        # poll cannot restart this clock, even after eviction from the cache.
        evidence = result.get("import_evidence")
        outcome = result["outcome"]
        if (
            self.staged is not None
            and self.confirmation is None
            and outcome in ("imported", "failed")
            and evidence
            and evidence[outcome] == evidence["targets"] > 0
        ):
            self.confirmation = outcome, evidence["targets"], import_clock()

    def timing_ms(self, stage, cached):
        if self.admission is None:
            return None
        _, admitted = self.admission
        intervals = {"admission": self.admission}
        if stage == "in_progress":
            intervals["staging"] = admitted, import_clock()
        elif stage == "staged":
            if self.staged is None:
                return None  # The staged row became visible but its sync failed.
            intervals["staging"] = admitted, self.staged
            evidence = cached.get("import_evidence") if cached else None
            if evidence and self.confirmation is not None:
                outcome, targets, observed = self.confirmation
                if cached["outcome"] == outcome and evidence["targets"] == targets:
                    intervals["confirmation"] = self.staged, observed
            elif evidence and cached["outcome"] == "unknown":
                intervals["waiting"] = self.staged, import_clock()
        elapsed = {}
        for key, (start, end) in intervals.items():
            if (
                start is None
                or end is None
                or not 0 <= (end - start) // 1_000_000 < 1 << 53
            ):
                return None
            elapsed[key] = (end - start) // 1_000_000
        return elapsed


class ClientHistoryObserver:
    """One optional worker. Polls update cached outcomes, only removals add counts.

    staged_jobs(offset, limit) must return original journal row references after
    releasing the journal locks. Call removed once outside those locks after a
    durable deletion. A process exit before delivery can lose that final count.
    """

    def __init__(
        self,
        staged_jobs,
        on_final,
        *,
        interval=30,
        batch_size=8,
        capacity=256,
        max_age=300,
        queue_checks=False,
    ):
        if any(type(n) is not int or n < 1 for n in (batch_size, capacity)) or any(
            type(n) not in (int, float) or not 0 < n <= threading.TIMEOUT_MAX
            for n in (interval, max_age)
        ):
            raise ValueError("invalid history observer limits")
        self._staged_jobs = staged_jobs
        self._on_final = on_final
        self._interval = interval
        self._batch_size = batch_size
        self._capacity = capacity
        self._max_age = max_age
        self._queue_checks = queue_checks
        self._offset = 0
        self._condition = threading.Condition(threading.Lock())
        self._closed = False
        self._cache = {}
        self._live = {}
        self._generation = 0
        self._finals = {}
        self._overflow = Counter()
        self._retired = deque(maxlen=capacity)
        self._finishing = None
        self._polling = None
        self._worker = threading.Thread(target=self._run, daemon=True)

    def start(self):
        self._worker.start()

    def close(self, timeout=1):
        """Stop scans and allow pending finals to drain within the caller's budget."""
        with self._condition:
            self._closed = True
            self._cache.clear()
            self._live.clear()
            self._retired.clear()
            self._polling = None
            self._condition.notify()
        if self._worker.is_alive():
            self._worker.join(timeout)
        return not self._worker.is_alive()

    def outcome(self, job, *, evict=True):
        return self.observation(job, evict=evict)["outcome"]

    def observation(self, job, *, evict=True):
        """Only the exact current row can use a fresh observation."""
        with self._condition:
            cached = self._cache.get(id(job))
            if cached and cached[0] is job and _history_eligible(job):
                age = time.monotonic() - cached[1]
                if age < self._max_age:
                    if age >= QUEUE_MAX_AGE and "queue_reason" in cached[2]:
                        return {
                            k: v for k, v in cached[2].items() if k != "queue_reason"
                        }
                    return cached[2]
                if evict:
                    del self._cache[id(job)]
            return {"outcome": "unknown"}

    def _retire(self, job):
        # Keep the original row briefly for duplicate notifications. A bare
        # object id could otherwise match a different row after reuse.
        if not self._closed:
            self._retired.append((time.monotonic() + min(5, self._max_age), job))

    def _removed(self, job):
        return (
            id(job) in self._finals
            or self._finishing is job
            or any(old is job for _, old in self._retired)
        )

    def removed(self, job, *, observed_at=None, credit=None):
        """Queue a final check without waiting for a client or the counts writer."""
        if observed_at is None:
            observed_at = time.time()
        if not _history_eligible(job, final=True):
            return False
        with self._condition:
            if self._closed or self._removed(job):
                return False
            self._generation += 1
            self._live.pop(id(job), None)
            self._cache.pop(id(job), None)
            if self._polling is job:
                self._polling = None
            if len(self._finals) < self._capacity:
                self._finals[id(job)] = (job, observed_at, credit)
            else:
                self._overflow[job["category"]] += 1
                self._retire(job)
            self._condition.notify()
            return True

    def _batch(self):
        with self._condition:
            generation = self._generation
        try:
            rows = self._staged_jobs(self._offset, self._batch_size)
            if self._offset and not rows:
                self._offset = 0
                rows = self._staged_jobs(0, self._batch_size)
            self._offset = (
                self._offset + len(rows) if len(rows) == self._batch_size else 0
            )
            live = {
                id(job): job
                for job in rows
                if job is not None and _history_eligible(job)
            }
        except Exception:  # noqa: BLE001 - a later scan can recover without disclosing rows
            log("Client history snapshot unavailable")
            return False
        with self._condition:
            # A removal during the unlocked journal snapshot may have
            # invalidated a row before we could register it for cancellation.
            if self._closed or generation != self._generation:
                return False
            self._live = live
            return bool(live)

    def _retry_wait(self, delay):
        with self._condition:
            return self._condition.wait_for(lambda: self._closed, delay)

    def _queue_admission(self, job, observed_at):
        if job["category"] in CATEGORIES:
            completion = job.get("completion_on")
            if (
                type(completion) is not int
                or not job["added_on"] <= completion < observed_at
            ):
                return None
            admitted = job["added_on"]
        else:
            news = Bridge.usenet
            uid = job["nzo_id"]
            if news is None:
                return None
            with news.lock:
                if news.jobs.get(uid) is not job:
                    return None
                admitted = news.admitted_at.get(uid)
        with self._condition:
            return admitted if not self._closed and self._polling is job else None

    def _read(self, job, observed_at, *, final=False):
        try:
            category = job["category"]
            torrent = category in CATEGORIES
            staged = _history_eligible(job)
            options = {}
            if self._queue_checks and staged and not final:
                options["queue_admission"] = lambda: self._queue_admission(
                    job, observed_at
                )
            result = client_history(
                category,
                job.get("hash" if torrent else "nzo_id"),
                added_on=job.get("added_on") if torrent else None,
                completion_on=job.get("completion_on") if torrent and staged else None,
                observed_at=observed_at,
                final=final,
                staged=staged,
                retry_wait=self._retry_wait,
                **options,
            )
            if not staged and result["imported"]:
                return {**result, "outcome": "unknown", "imported": 0}
            return result
        except Exception:  # noqa: BLE001 - keep the observer running without logging client data
            log("Client history lookup unavailable")
            return _history_result("unavailable")

    def _poll(self):
        with self._condition:
            if self._closed or not self._live:
                return
            job = self._live.pop(next(iter(self._live)))
            if self._removed(job):
                return
            self._polling = job
        started = time.monotonic()
        result = self._read(job, time.time())
        with self._condition:
            # Removal cancels an active lookup even if enough subsequent
            # removals evict the row from the bounded duplicate guard.
            if self._closed or self._polling is not job:
                return
            self._polling = None
            # Retain the original object so a recycled Python id or same-second
            # re-grab of the same hash can never inherit this evidence.
            self._cache.pop(id(job), None)
            if isinstance(job, LiveJob):
                job.observe(result)
            self._cache[id(job)] = (job, started, result)
            if len(self._cache) > self._capacity:
                del self._cache[next(iter(self._cache))]

    def _report(self, category, result, *, jobs=1, overflow=False):
        try:
            self._on_final(category, result, jobs=jobs, overflow=overflow)
        except Exception:  # noqa: BLE001 - a retry could double count an already committed write
            log("Client history counts unavailable")

    def _finish(self, job, cutoff, credit=None):
        # The worker holds no locks here. Queue delays never move the cutoff.
        remaining = int(cutoff) + 1 - time.time()
        if remaining > 0:
            time.sleep(min(remaining, 1))
        result = self._read(job, cutoff, final=True)
        if credit is not None:
            credit(result["outcome"])
        self._report(job["category"], result)
        with self._condition:
            self._retire(job)
            self._finishing = None

    def _run(self):
        due = 0
        burst = 0
        while True:
            final = None
            overflow = None
            with self._condition:
                pending = self._finals or self._overflow
                if self._closed and not pending:
                    return
                now = time.monotonic()
                while self._retired and self._retired[0][0] <= now:
                    self._retired.popleft()
                delay = due - now
                live_pending = bool(self._live)
                live_due = live_pending or delay <= 0
                if pending and (
                    self._closed or not live_due or burst < self._batch_size
                ):
                    if self._finals:
                        final = self._finals.pop(next(iter(self._finals)))
                        self._finishing = final[0]
                    overflow, self._overflow = self._overflow, Counter()
                elif not live_due:
                    if self._retired:
                        delay = min(delay, self._retired[0][0] - now)
                    self._condition.wait(delay)
                    continue
            if final or overflow:
                burst += 1
                if final:
                    self._finish(*final)
                for category, count in overflow.items():
                    self._report(
                        category,
                        _history_result("unavailable"),
                        jobs=count,
                        overflow=True,
                    )
            elif live_pending:
                burst = 0
                self._poll()
            else:
                if not self._batch():
                    burst = 0
                due = time.monotonic() + self._interval


def multipart_body(fields, file_name, file_data, boundary):
    """A multipart/form-data body for GoStorm's /torrent/upload."""
    parts = [
        f'--{boundary}\r\nContent-Disposition: form-data; name="{k}"\r\n\r\n{v}\r\n'.encode()
        for k, v in fields.items()
    ]
    parts.append(
        f'--{boundary}\r\nContent-Disposition: form-data; name="file"; '
        f'filename="{file_name}"\r\nContent-Type: application/x-bittorrent\r\n\r\n'.encode()
        + file_data
        + b"\r\n"
    )
    return b"".join(parts) + f"--{boundary}--\r\n".encode()


def parse_form(content_type, body, *, filenames=False):
    """Fields and uploaded files of a form request: ({name: value}, [(name, bytes)])."""
    if content_type.startswith("application/x-www-form-urlencoded"):
        fields = urllib.parse.parse_qs(
            body.decode(errors="replace"), keep_blank_values=True
        )
        return {k: v[0] for k, v in fields.items()}, []
    if not content_type.startswith("multipart/form-data"):
        return {}, []
    message = email.parser.BytesParser(policy=email.policy.HTTP).parsebytes(
        b"Content-Type: " + content_type.encode() + b"\r\n\r\n" + body
    )
    fields, files = {}, []
    for part in message.iter_parts():
        name = part.get_param("name", header="content-disposition")
        payload = part.get_payload(decode=True) or b""
        if part.get_filename() is not None:
            files.append(
                (name, payload, part.get_filename()) if filenames else (name, payload)
            )
        elif name:
            fields[name] = payload.decode(errors="replace")
    return fields, files


# --- what was grabbed -----------------------------------------------------------------


def sonarr_release_field(row, name):
    data = row.get("data", {})
    if not isinstance(data, dict):
        raise TypeError("invalid Sonarr release")
    values = [value for key, value in data.items() if key.casefold() == name]
    if not values:
        return None
    if any(value != values[0] for value in values):
        raise LookupError("conflicting Sonarr release fields")
    return values[0]


def sonarr_grabs(page, info_hash, added_on, *, initial=None):
    """Keep distinct episodes from one complete, current Sonarr grab."""
    records = _history_records(page)
    if records is None or type(added_on) is not int or added_on <= 0:
        raise LookupError("incomplete Sonarr history")
    # IDs order the inserts even when the response is sorted newest first.
    # A clock reversal would make the boundary between attempts unreliable.
    now = time.time()
    previous = 0
    episodes = {}
    releases = set()
    stamps = set()
    for row in sorted(records, key=lambda r: r["id"]):
        if (
            row.get("eventType") != "grabbed"
            or not isinstance(row.get("downloadId"), str)
            or row["downloadId"].lower() != info_hash.lower()
        ):
            raise LookupError("unexpected Sonarr history row")
        stamp, _ = _history_time(row.get("date"))
        if stamp < previous or stamp > now * HISTORY_TICKS_PER_SECOND:
            raise LookupError("inconsistent Sonarr history dates")
        previous = stamp
        if stamp < (added_on + 1) * HISTORY_TICKS_PER_SECOND:
            continue
        if (
            not isinstance(row.get("sourceTitle"), str)
            or not row["sourceTitle"].strip()
            or any(
                type(row.get(key)) is not int or row[key] <= 0
                for key in ("seriesId", "episodeId")
            )
        ):
            raise LookupError("invalid Sonarr grab")
        kind = sonarr_release_field(row, "releasetype")
        guid = sonarr_release_field(row, "guid")
        if kind not in (
            None,
            "Unknown",
            "SingleEpisode",
            "MultiEpisode",
            "SeasonPack",
        ) or (guid is not None and not isinstance(guid, str)):
            raise LookupError("invalid Sonarr release")
        releases.add((row["seriesId"], row["sourceTitle"], kind, guid))
        stamps.add(stamp)
        episodes.setdefault(row["episodeId"], row)
    if initial and records and initial not in records:
        raise LookupError("Sonarr grab changed during refresh")
    if not episodes:
        return []
    if len(releases) != 1:
        raise LookupError("ambiguous Sonarr grab")
    _, _, kind, _ = releases.pop()
    # Sonarr timestamps each member separately. Only an explicit pack or
    # multi-episode release can establish a group across different timestamps.
    if len(episodes) > 1 and (
        kind in ("SingleEpisode", "Unknown")
        or (len(stamps) > 1 and kind not in ("SeasonPack", "MultiEpisode"))
    ):
        raise LookupError("ambiguous Sonarr episode targets")
    return list(episodes.values())


def refresh_sonarr_history(path, records, timeout, info_hash, added_on, pack):
    try:
        page = app_get("sonarr", path, timeout=timeout)
    except urllib.error.HTTPError as error:
        error.close()
        if error.code not in (429, 500, 502, 503, 504):
            raise
    except (
        urllib.error.URLError,
        ConnectionError,
        TimeoutError,
    ):
        pass
    else:
        return sonarr_grabs(page, info_hash, added_on, initial=records[0]) or records
    if not pack:
        log(
            "Sonarr history refresh temporarily unavailable; using the initial grab record"
        )
    return records


def grab_history(
    app,
    info_hash,
    *,
    added_on,
    check_current=lambda: None,
    single_season=lambda _: False,
):
    """The grab records Radarr or Sonarr wrote for this download, waiting for them."""
    deadline = time.monotonic() + HISTORY_WAIT
    query = urllib.parse.urlencode(
        {"downloadId": info_hash.upper(), "eventType": 1, "pageSize": 250}
    )
    path = f"/history?{query}"
    poll_interval = 3
    while True:
        check_current()
        page = app_get(app, path)
        check_current()
        records = (
            sonarr_grabs(page, info_hash, added_on)
            if app == "sonarr"
            else (page or {}).get("records", [])
        )
        if records:
            if app != "sonarr" or len(records) != 1:
                return records
            # One ordinary grab gets a settling read. A declared pack needs
            # another target or independent proof of a one-episode season.
            kind = sonarr_release_field(records[0], "releasetype")
            pack = kind in ("SeasonPack", "MultiEpisode")
            checked = False
            while time.monotonic() + poll_interval < deadline:
                time.sleep(poll_interval)
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    break
                check_current()
                records = refresh_sonarr_history(
                    path, records, min(60, remaining), info_hash, added_on, pack
                )
                if not pack or len(records) > 1:
                    return records
                if kind == "SeasonPack" and not checked:
                    if single_season(records[0]):
                        return records
                    checked = True
            if pack:
                raise LookupError("incomplete Sonarr pack")
            return records
        if time.monotonic() > deadline:
            raise LookupError(f"{app} recorded no grab for {info_hash}")
        time.sleep(poll_interval)


MOVIE_YEAR = re.compile(r"(?<![a-z0-9])(?:19|20)[0-9]{2}(?![a-z0-9])")
MOVIE_AMBIGUOUS = re.compile(
    r"i|ii|iii|iv|v|vi|vii|viii|ix|x|part|chapter|vol|volume|disc|episode|season|"
    r"movie|film|main|feature|unknown|untitled|cut|directors|edition|extended|"
    r"remastered|release|bluray|web|rip|complete"
)
MOVIE_OTHER = re.compile(
    r"[/\\]|(?<![a-z0-9])(?:sample|extras?|bonus|trailer|preview|s[0-9]+e[0-9]+)(?![a-z0-9])"
)


def fold_movie_title(title):
    folded = unicodedata.normalize("NFKD", title.casefold())
    return "".join(c for c in folded if not unicodedata.combining(c))


def movie_title_conflict(movie, candidate):
    """Report only a clearly delimited, unrelated title, never a year alone."""
    title = movie.get("title")
    year = movie.get("year")
    if (
        type(year) is not int
        or not 1900 <= year <= 2099
        or not isinstance(title, str)
        or len(title) > 512
        or not isinstance(candidate, str)
        or len(candidate) > 512
        or not candidate.isprintable()
    ):
        return False

    candidate = fold_movie_title(candidate)
    years = list(MOVIE_YEAR.finditer(candidate))
    if len(years) != 1 or MOVIE_OTHER.search(candidate):
        return False
    prefix = candidate[: years[0].start()].rstrip(" ._-(")
    original = movie.get("originalTitle")
    aliases = movie.get("alternateTitles")
    # Same-year translations and neighbouring release dates need alias evidence.
    if abs(int(years[0][0]) - year) <= 1 and (not original or aliases is None):
        return False
    if aliases is None:
        aliases = []
    if not isinstance(aliases, list) or len(aliases) > 256:
        return False

    def distinctive(text):
        if not re.fullmatch(r"[a-z ._-]+", text):
            return set()
        words = set(re.findall("[a-z]+", text))
        if any(MOVIE_AMBIGUOUS.fullmatch(word) for word in words):
            return set()
        return {
            word for word in words if len(word) >= 3 and re.search("[aeiou]", word)
        } - {"the", "and", "for"}

    actual = distinctive(prefix)
    requested = distinctive(fold_movie_title(title))
    if len(actual) < 2 or len(requested) < 2 or actual & requested:
        return False
    names = [
        entry.get("title") if isinstance(entry, dict) else None for entry in aliases
    ]
    names.append(title)
    if original is not None:
        names.append(original)
    compact = re.sub("[^a-z]", "", prefix)
    for name in names:
        if not isinstance(name, str) or len(name) > 512 or not name.strip():
            return False
        alias = re.findall("[a-z]+", fold_movie_title(name))
        if actual.intersection(alias) or compact == "".join(alias):
            return False
    return True


def library_request(
    app,
    info_hash,
    *,
    added_on=None,
    release_title=None,
    info=None,
    check_current=lambda: None,
):
    """The Library add fields for what Radarr or Sonarr grabbed with this hash."""

    prefetched = {}

    def metadata(path, *, prefetch=False):
        check_current()
        if path in prefetched:
            return prefetched.pop(path)
        result = app_get(app, path)
        if prefetch:
            prefetched[path] = result
        return result

    def single_season(row):
        series = metadata(f"/series/{row['seriesId']}", prefetch=True)
        seasons = series.get("seasons")
        if not isinstance(seasons, list):
            return False
        episode = metadata(f"/episode/{row['episodeId']}", prefetch=True)
        matches = [
            s for s in seasons if s.get("seasonNumber") == episode.get("seasonNumber")
        ]
        if len(matches) != 1 or type(matches[0]["seasonNumber"]) is not int:
            return False
        total = (matches[0].get("statistics") or {}).get("totalEpisodeCount")
        return type(total) is int and total == 1

    records = grab_history(
        app,
        info_hash,
        added_on=added_on,
        check_current=check_current,
        single_season=single_season,
    )
    if app == "radarr":
        movie = metadata(f"/movie/{records[0]['movieId']}")
        if len(records) == 1:
            filename = torrent_movie_filename(info)
            if movie_title_conflict(movie, filename):
                log(
                    "Radarr movie warning: torrent video filename conflicts with requested title"
                )
            elif movie_title_conflict(movie, release_title) or movie_title_conflict(
                movie, records[0].get("sourceTitle")
            ):
                log(
                    "Radarr movie warning: release title conflicts with requested title"
                )
        fields = {"type": "movie", "title": movie["title"], "year": movie.get("year")}
        if movie.get("imdbId"):
            fields["imdb"] = movie["imdbId"]
        return fields
    series_id = records[0]["seriesId"]
    series = metadata(f"/series/{series_id}")
    if (
        type(series.get("id")) is not int
        or series["id"] != series_id
        or not isinstance(series.get("title"), str)
        or not series["title"].strip()
    ):
        raise ValueError("invalid Sonarr series")
    seasons, numbers = set(), set()
    for row in records:
        episode = metadata(f"/episode/{row['episodeId']}")
        if (
            any(
                type(episode.get(key)) is not int
                for key in ("id", "seriesId", "seasonNumber", "episodeNumber")
            )
            or episode["id"] != row["episodeId"]
            or episode["seriesId"] != series_id
            or episode["seasonNumber"] < 0
            or episode["episodeNumber"] <= 0
        ):
            raise ValueError("invalid Sonarr episode")
        seasons.add(episode["seasonNumber"])
        numbers.add(episode["episodeNumber"])
    if len(seasons) != 1:
        raise ValueError(f"grab spans seasons {sorted(seasons)}; file it by hand")
    fields = {"type": "tv", "title": series["title"], "season": seasons.pop()}
    if len(numbers) == 1:
        if len(records) > 1 and sonarr_release_field(records[0], "releasetype") in (
            "SeasonPack",
            "MultiEpisode",
        ):
            raise LookupError("conflicting Sonarr pack metadata")
        fields["episode"] = numbers.pop()
    first_aired = (series.get("firstAired") or "")[:10]
    if first_aired:
        fields["first_air_date"] = first_aired
    return fields


# --- local daily statistics ----------------------------------------------------------

STATS_FILE = "stats.json"
STATS_LIMIT = 256 * 1024
STATS_MAX = (1 << 63) - 1
STATS_ERRORS = (OSError, ValueError, TypeError, RuntimeError, OverflowError)
SUBMISSIONS = frozenset(
    {
        "posts",
        "items",
        "deduplicated_posts",
        "deduplicated_items",
        "jobs",
        "retries",
        "saturated",
        "admission_failed",
        "staged",
        "interrupted",
    }
)
TORRENT_POLLS = frozenset({"info_polls", "files_polls", "properties_polls"})
SAB_POLLS = frozenset({"queue_polls", "history_polls"})
CLIENT_OUTCOMES = {
    code: f"client_{code}_jobs"
    for code in ("imported", "failed", "mixed", "partial", "unknown", "unavailable")
}
CLIENT_ROWS = {
    name: f"client_{name}_rows" for name in ("grabbed", "imported", "failed")
}
CLIENT_EVENTS = frozenset(
    (*CLIENT_OUTCOMES.values(), *CLIENT_ROWS.values(), "client_overflow_jobs")
)
STATS_EVENTS = {
    **dict.fromkeys(
        CATEGORIES,
        SUBMISSIONS | CLIENT_EVENTS | TORRENT_POLLS | {"failed", "oversized"},
    ),
    **dict.fromkeys(
        USENET_CATEGORIES,
        SUBMISSIONS
        | CLIENT_EVENTS
        | SAB_POLLS
        | {"held", "rejected", "busy_uploads", "oversized_uploads"},
    ),
    "unknown-cloud": TORRENT_POLLS,
    "unknown-usenet": SAB_POLLS,
}


def stats_day():
    return datetime.now(UTC).date()


def stats_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError
    return fields


def stats_stamp(info):
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
        raise ValueError
    return info.st_dev, info.st_ino, info.st_ctime_ns, info.st_size


def valid_counts(category, totals):
    return (
        category in STATS_EVENTS
        and isinstance(totals, dict)
        and bool(totals)
        and all(
            event in STATS_EVENTS[category] and type(n) is int and 0 < n <= STATS_MAX
            for event, n in totals.items()
        )
    )


def retained_days(days, today):
    kept = {}
    for key, rows in days.items():
        day = date.fromisoformat(key)
        if key != day.isoformat() or day > today:
            raise ValueError
        if (today - day).days < 30:
            kept[key] = rows
    return kept


def read_stats(directory, filename):
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    for _ in range(3):
        with os.fdopen(os.open(filename, flags, dir_fd=directory), "rb") as stream:
            info = os.fstat(stream.fileno())
            if stat.S_ISREG(info.st_mode) and info.st_nlink == 0:
                # A writer replaced the snapshot between open and fstat.
                continue
            stamp = stats_stamp(info)
            raw = stream.read(STATS_LIMIT + 1)
            break
    else:
        raise ValueError
    if len(raw) > STATS_LIMIT:
        raise ValueError
    result = json.loads(raw, object_pairs_hook=stats_fields)
    if (
        not isinstance(result, dict)
        or set(result) != {"version", "days"}
        or type(result["version"]) is not int
        or result["version"] != 1
        or not isinstance(result["days"], dict)
        or len(result["days"]) > 30
    ):
        raise ValueError
    return result["days"], stamp


def read_counts(directory):
    days, stamp = read_stats(directory, STATS_FILE)
    for rows in days.values():
        if (
            not isinstance(rows, dict)
            or not rows
            or not all(
                valid_counts(category, totals) for category, totals in rows.items()
            )
        ):
            raise ValueError
    return days, stamp


def replace_stats(directory, filename, days, stamp):
    temporary = ".stats-" + secrets.token_hex(16)
    flags = os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW
    fd = os.open(temporary, flags, 0o600, dir_fd=directory)
    try:
        with os.fdopen(fd, "w") as stream:
            json.dump({"version": 1, "days": days}, stream)
        current = None
        with contextlib.suppress(FileNotFoundError):
            current = stats_stamp(
                os.stat(filename, dir_fd=directory, follow_symlinks=False)
            )
        if current != stamp:
            raise ValueError
        os.replace(temporary, filename, src_dir_fd=directory, dst_dir_fd=directory)
        return stats_stamp(os.stat(filename, dir_fd=directory, follow_symlinks=False))
    finally:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(temporary, dir_fd=directory)


def show_counts():
    # The reader never locks, initializes or repairs the state directory.
    try:
        if len(STATE_DIR.parts) > 64:
            raise ValueError
        with contextlib.ExitStack() as stack:
            directory = None
            for part in STATE_DIR.parts or (".",):
                if part == "..":
                    raise ValueError
                directory = stack.enter_context(open_directory(part, parent=directory))
            days, _ = read_counts(directory)
            days = retained_days(days, stats_day())
    except STATS_ERRORS:
        print(json.dumps({"status": "degraded"}))
        sys.exit(2)
    print(json.dumps({"status": "ok", "version": 1, "days": days}, sort_keys=True))


class DailyCounts:
    """One writer, using the locked directory descriptor for its whole lifetime."""

    def __init__(self, directory):
        self.directory = directory
        self.lock = threading.Lock()
        self.timer = None
        self.dirty = False
        self.degraded = False
        try:
            try:
                days, self.stamp = read_counts(directory)
            except FileNotFoundError:
                days, self.stamp = {}, None
            self.days = retained_days(days, stats_day())
            if self.stamp is None or len(self.days) != len(days):
                self.save()
        except STATS_ERRORS:
            self.degrade()

    def degrade(self):
        # A stale snapshot is preferable to replacing unrecognized state.
        self.degraded = True
        with contextlib.suppress(OSError, ValueError):
            log("Bridge statistics degraded")

    def save(self):
        self.stamp = replace_stats(self.directory, STATS_FILE, self.days, self.stamp)
        self.dirty = False

    def flush_polls(self):
        with self.lock:
            self.timer = None
            if self.dirty and not self.degraded:
                try:
                    self.days = retained_days(self.days, stats_day())
                    self.save()
                except STATS_ERRORS:
                    self.degrade()

    def record(self, category, *, poll=False, **changes):
        with self.lock:
            if self.degraded:
                return
            try:
                if not valid_counts(category, changes):
                    raise ValueError
                today = stats_day()
                self.days = retained_days(self.days, today)
                rows = self.days.setdefault(today.isoformat(), {})
                totals = Counter(rows.get(category, {}))
                totals.update(changes)
                if not valid_counts(category, totals):
                    raise ValueError
                rows[category] = totals
                if not poll:
                    self.save()
                else:
                    self.dirty = True
                    if self.timer is None:
                        self.timer = threading.Timer(30, self.flush_polls)
                        self.timer.daemon = True
                        self.timer.start()
            except STATS_ERRORS:
                self.degrade()


def count(category, **changes):
    """Add positive stage deltas together, outside the job locks."""
    if Bridge.counts is not None:
        Bridge.counts.record(category, **changes)


def count_client_history(category, result, *, jobs, overflow):
    """Credit only the final observation, on the day the worker records it."""
    changes = {CLIENT_OUTCOMES[result["outcome"]]: jobs}
    if overflow:
        changes["client_overflow_jobs"] = jobs
    for name, event in CLIENT_ROWS.items():
        if result[name] > 0:
            changes[event] = result[name]
    count(category, **changes)


class StatsWriter:
    @contextlib.contextmanager
    def writer(self):
        stop = threading.Event()

        def run():
            try:
                while not stop.wait(ADMISSION_FLUSH):
                    self.flush(directory)
                    if self.degraded:
                        return
                self.flush(directory)
            finally:
                os.close(directory)

        directory = None
        try:
            # A slow final flush must retain the writer lock and its own fd.
            directory = os.dup(self.directory)
            worker = threading.Thread(target=run, daemon=True)
            worker.start()
        except (OSError, RuntimeError):
            if directory is not None:
                os.close(directory)
            self.degrade()
            yield
            return
        try:
            yield
        finally:
            stop.set()
            worker.join(1)
            if worker.is_alive():
                with contextlib.suppress(OSError, ValueError):
                    log("Bridge statistics still draining at shutdown")


SUBMISSION_FILE = "submissions.json"
SUBMISSION_LIMIT = 512 << 10
SUBMISSION_MAX = 2048
SUBMISSION_FIELDS = (
    "accepted",
    "pending",
    "imported",
    "failed",
    "mixed",
    "partial",
    "unknown",
)
SUBMISSION_SOURCES = {"Torrent": "torrents.json", "Usenet": "usenet.json"}


def submission_tag(stamp, key=""):
    # The generation changes on every journal publication, even for
    # byte-identical same-second re-grabs. Never persist the underlying key.
    return hashlib.sha256(f"{stamp}/{key}".encode()).hexdigest()


def submission_stamp(directory, name):
    info = os.stat(name, dir_fd=directory, follow_symlinks=False)
    if stat.S_IMODE(info.st_mode) != 0o600 or info.st_uid != os.geteuid():
        raise ValueError
    return stats_stamp(info)


def validate_submissions(data, today):
    if (
        not isinstance(data, dict)
        or set(data) != {"version", "days", "active"}
        or type(data["version"]) is not int
        or data["version"] != 1
        or not isinstance(data["days"], dict)
        or len(data["days"]) > 30
        or not isinstance(data["active"], dict)
        or data["active"].keys() - SUBMISSION_SOURCES.keys()
    ):
        raise ValueError
    days = data["days"]
    retained_days(days, today)
    pending = Counter()
    for day, groups in days.items():
        if not isinstance(groups, dict) or not groups:
            raise ValueError
        for category, row in groups.items():
            if (
                category not in DASHBOARD_SOURCES
                or not isinstance(row, dict)
                or set(row) != set(SUBMISSION_FIELDS)
                or any(type(n) is not int or not 0 <= n < 1 << 53 for n in row.values())
                or not row["accepted"]
                or sum(row.values()) != 2 * row["accepted"]
            ):
                raise ValueError
            pending[day, category] = row["pending"]
    for kind, group in data["active"].items():
        if not isinstance(group, list) or len(group) != 2:
            raise ValueError
        generation, bindings = group
        if (
            not re.fullmatch("[0-9a-f]{64}", generation)
            or not isinstance(bindings, dict)
            or not 0 < len(bindings) <= SUBMISSION_MAX
        ):
            raise ValueError
        for token, binding in bindings.items():
            if (
                not re.fullmatch("[0-9a-f]{64}", token)
                or not isinstance(binding, list)
                or len(binding) != 2
            ):
                raise ValueError
            day, category = binding
            if (day, category) not in pending or (category in CATEGORIES) != (
                kind == "Torrent"
            ):
                raise ValueError
            pending[day, category] -= 1
    if any(pending.values()):
        raise ValueError


class SubmissionDays(StatsWriter):
    """One bounded ledger. Job locks precede this lock, never the reverse.
    Only the writer touches the optional file after startup.
    """

    def __init__(self, directory):
        self.directory = directory
        self.lock = threading.Lock()
        self.days = {}
        self.live = {kind: {} for kind in SUBMISSION_SOURCES}
        self.generations = {}
        self.previous = {}
        self.stamp = None
        self.dirty = self.degraded = False
        try:
            self.load()
        except STATS_ERRORS:
            self.degrade()

    def degrade(self):
        with self.lock:
            self._degrade_locked()

    def _degrade_locked(self):
        # No future pruning or attribution is possible until restart.
        self.degraded = True
        self.live.clear()
        self.previous.clear()
        self.generations.clear()
        self.days.clear()

    def load(self):
        try:
            self.stamp = submission_stamp(self.directory, SUBMISSION_FILE)
        except FileNotFoundError:
            return
        flags = os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW
        with os.fdopen(
            os.open(SUBMISSION_FILE, flags, dir_fd=self.directory), "rb"
        ) as stream:
            raw = stream.read(SUBMISSION_LIMIT + 1)
            if (
                len(raw) > SUBMISSION_LIMIT
                or stats_stamp(os.fstat(stream.fileno())) != self.stamp
            ):
                raise ValueError
        data = json.loads(raw, object_pairs_hook=stats_fields)
        today = stats_day()
        validate_submissions(data, today)
        self.days = retained_days(data["days"], today)
        self.dirty = len(data["days"]) != len(self.days)
        for kind, (generation, bindings) in data["active"].items():
            # Check before startup recovery replaces either journal.
            try:
                current = submission_stamp(self.directory, SUBMISSION_SOURCES[kind])
            except (OSError, ValueError):
                current = None
            if current and generation == submission_tag(current):
                self.previous[kind] = generation, bindings
            else:
                self.abandon(bindings)

    def abandon(self, bindings):
        for day, category in bindings.values():
            if day in self.days:
                row = self.days[day][category]
                row["pending"] -= 1
                row["unknown"] += 1
        self.dirty = True

    def restored(self):
        # A disabled or unreadable journal has no current identity to follow.
        for _, bindings in self.previous.values():
            self.abandon(bindings)
        self.previous.clear()

    def prune(self, today):
        days = retained_days(self.days, today)
        if len(days) != len(self.days):
            self.days = days
            for kind, entries in self.live.items():
                self.live[kind] = {k: v for k, v in entries.items() if v[0] in days}
            self.dirty = True

    def committed(self, kind, rows, stamp, claims, claimed):
        # Called after a successful journal sync under its owning lock.
        with self.lock:
            if self.degraded:
                return
            try:
                if not stamp:
                    raise ValueError
                today = stats_day()
                self.prune(today)
                live = self.live[kind]
                if previous := self.previous.pop(kind, None):
                    generation, bindings = previous
                    for key, job in rows.items():
                        token = submission_tag(generation, key)
                        binding = bindings.get(token)
                        if binding and binding[1] == job["category"]:
                            if binding[0] in self.days:
                                live[key] = tuple(binding)
                            del bindings[token]
                    if bindings:  # Impossible in the same journal generation.
                        raise ValueError
                for key, (day, category) in list(live.items()):
                    job = rows.get(key)
                    if key in claims or not job or job["category"] != category:
                        result = "unknown"
                    elif job.get("state") == "error" or job.get("status") == "Failed":
                        result = "failed"
                    else:
                        continue
                    counts = self.days[day][category]
                    counts["pending"] -= 1
                    counts[result] += 1
                    del live[key]
                for key in claims:
                    category = rows[key]["category"]
                    if claimed > today or (today - claimed).days >= 30:
                        raise ValueError
                    day = claimed.isoformat()
                    counts = self.days.setdefault(day, {}).setdefault(
                        category, dict.fromkeys(SUBMISSION_FIELDS, 0)
                    )
                    if counts["accepted"] >= (1 << 53) - 1:
                        raise ValueError
                    counts["accepted"] += 1
                    if len(live) < SUBMISSION_MAX:
                        live[key] = day, category
                        counts["pending"] += 1
                    else:
                        counts["unknown"] += 1
                self.generations[kind] = submission_tag(stamp)
                self.dirty = True
            except (KeyError, *STATS_ERRORS):
                self._degrade_locked()

    def receipt(self, kind, key):
        # Capture before deleting an eligible row. Only a durable removal can
        # enqueue this one-shot receipt with that exact final observation.
        with self.lock:
            if self.degraded:
                return {}
            binding = self.live[kind].get(key)
        if not binding:
            return {}
        day, category = binding

        def credit(result):
            nonlocal binding
            with self.lock:
                if not binding or self.degraded or day not in self.days:
                    return
                binding = None
                if result in ("imported", "failed", "mixed", "partial"):
                    counts = self.days[day][category]
                    counts["unknown"] -= 1
                    counts[result] += 1
                    self.dirty = True

        return {"credit": credit}

    def flush(self, directory=None):
        directory = self.directory if directory is None else directory
        try:
            with self.lock:
                if self.degraded:
                    return
                today = stats_day()
                self.prune(today)
                if not self.dirty:
                    return
                days = {
                    day: {c: r.copy() for c, r in groups.items()}
                    for day, groups in self.days.items()
                }
                live = [
                    (kind, self.generations[kind], entries.copy())
                    for kind, entries in self.live.items()
                    if entries
                ]
                self.dirty = False
            active = {
                kind: [
                    generation,
                    {
                        submission_tag(generation, key): list(v)
                        for key, v in entries.items()
                    },
                ]
                for kind, generation, entries in live
            }
            del live
            data = {"version": 1, "days": days, "active": active}
            validate_submissions(data, today)

            def unchanged():
                if not os.path.samestat(
                    os.fstat(directory), os.stat(STATE_DIR, follow_symlinks=False)
                ):
                    return False
                try:
                    return submission_stamp(directory, SUBMISSION_FILE) == self.stamp
                except FileNotFoundError:
                    return self.stamp is None

            self.stamp = save_journal(
                STATE_DIR / SUBMISSION_FILE,
                data,
                guard=unchanged,
                limit=SUBMISSION_LIMIT,
            )
            if not self.stamp:
                raise ValueError
        except (FilingCancelled, KeyError, *STATS_ERRORS):
            self.degrade()

    def snapshot(self):
        if not self.lock.acquire(blocking=False):
            return None
        try:
            if self.degraded:
                return None
            today = stats_day()
            days = retained_days(self.days, today)
            rows = []
            for day in sorted(days, reverse=True):
                for category, counts in days[day].items():
                    app, protocol = DASHBOARD_SOURCES[category]
                    rows.append(
                        {
                            "day": day,
                            "app": app,
                            "protocol": protocol,
                            "counts": counts.copy(),
                        }
                    )
            return {"today": today.isoformat(), "rows": rows}
        except STATS_ERRORS:
            return None
        finally:
            self.lock.release()


class JournalOutcomes:
    """Per-journal evidence protected by the owning store lock."""

    def __init__(self):
        self.pending = {}
        self.saved = Counter()
        # Only live claims committed in this process. Recovery cannot prove
        # that a previous worker never started staging before it stopped.
        self.unstaged = {}
        self.removed_before_staging = 0

    def advance(self, key, job, row):
        # A saved readiness plan replaces the row but continues the same claim.
        if self.unstaged.get(key) is job:
            self.unstaged[key] = row

    def removed(self, key, job):
        # Called after durable deletion, before optional cleanup or history.
        if self.unstaged.pop(key, None) is not job:
            return
        if (job.get("state"), job.get("status")) in (
            ("metaDL", None),
            ("checkingDL", None),
            (None, "Queued"),
        ):
            self.removed_before_staging = min(
                (1 << 53) - 1, self.removed_before_staging + 1
            )

    def committed(self, rows):
        for key, (job, stage) in self.pending.items():
            if rows.get(key) is job:
                self.saved[job["category"], stage] += 1
        self.pending.clear()

    @contextlib.contextmanager
    def updating(self, lock):
        with lock:
            yield
            if not self.saved:
                return
            saved, self.saved = self.saved, Counter()
        for (category, stage), n in saved.items():
            count(category, **{stage: n})


@contextlib.contextmanager
def submission(category, items):
    # Collect under the job lock and persist only after releasing it.
    delta = Counter(posts=1, items=items)
    try:
        yield delta
    except TorrentBatchTooLarge:
        delta["oversized"] += 1
        raise
    except (OSError, RuntimeError):
        delta["admission_failed"] += 1
        raise
    finally:
        count(category, **+delta)


# --- torrent state --------------------------------------------------------------------


class JournalPaused(OSError):
    """The visible generation may not survive power loss. Stop until restart."""


class JournalPublished(JournalPaused):
    """The replace succeeded. Do not roll back its rows or staging links."""


def _write_journal(stream, rows, indent, limit):
    json.dump(rows, stream, indent=indent)
    if limit is not None and stream.tell() > limit:
        # Older journals can fit on disk but grow during recovery.
        stream.seek(0)
        stream.truncate()
        json.dump(rows, stream, separators=(",", ":"), ensure_ascii=False)
        if stream.tell() > limit:
            raise OSError("journal size limit")
    stream.flush()
    os.fsync(stream.fileno())


def _journal_stream(directory, name):
    flags = os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW
    fd = os.open(name, flags, 0o600, dir_fd=directory)
    return os.fdopen(fd, "w", encoding="utf-8")


def save_journal(path, rows, *, indent=None, guard=None, limit=None):
    temporary = f".{path.stem}-journal-{secrets.token_hex(16)}"
    published = False
    try:
        with (
            open_directory(path.parent) as directory,
            _journal_stream(directory, temporary) as stream,
        ):
            # Pin both inodes through publication. A readiness guard may run
            # arbitrary checks between the file sync and the rename.
            identity = os.fstat(stream.fileno())

            def same_file():
                current = os.stat(temporary, dir_fd=directory, follow_symlinks=False)
                return os.path.samestat(identity, current)

            def verify():
                parent = os.stat(path.parent, follow_symlinks=False)
                if not os.path.samestat(parent, os.fstat(directory)) or not same_file():
                    raise OSError("journal location changed")

            try:
                _write_journal(stream, rows, indent, limit)
                if guard is not None:
                    verify()
                    if not guard():
                        raise FilingCancelled
                verify()
                os.replace(
                    temporary, path.name, src_dir_fd=directory, dst_dir_fd=directory
                )
                published = True
                os.fsync(directory)
                # Optional evidence must never turn a committed job into an error.
                with contextlib.suppress(OSError, ValueError):
                    return stats_stamp(os.fstat(stream.fileno()))
            finally:
                if not published:
                    with contextlib.suppress(FileNotFoundError):
                        if same_file():
                            os.unlink(temporary, dir_fd=directory)
    except OSError as error:
        if published:
            raise JournalPublished(
                error.errno, "journal durability uncertain"
            ) from None
        raise


class JobJournal:
    """The owning lock serializes publication, the pause and all later writers."""

    paused = False
    claims = ()
    claimed = None

    @contextlib.contextmanager
    def admitting(self, keys):
        # A journal sync can cross midnight. One batch has one claim day,
        # and only publish() can credit it after the directory sync.
        if Bridge.submissions is not None:
            try:
                self.claimed = stats_day()
                self.claims = keys
            except STATS_ERRORS:
                Bridge.submissions.degrade()
        try:
            yield
        finally:
            self.claims = ()
            self.claimed = None

    def receipt(self, kind, key, job):
        if Bridge.submissions is not None and _history_eligible(job, final=True):
            return Bridge.submissions.receipt(kind, key)
        return {}

    def require_writable(self):
        if self.paused:
            raise JournalPaused

    def publish(self, kind, rows, **options):
        self.require_writable()
        try:
            stamp = save_journal(self.path, rows, **options)
        except JournalPublished:
            self.paused = True
            log(
                f"{kind} journal sync failed after replacement. Writes paused until restart."
            )
            raise
        self.outcomes.committed(rows)
        if Bridge.submissions is not None:
            Bridge.submissions.committed(kind, rows, stamp, self.claims, self.claimed)


class FilingCancelled(Exception):
    """The original job was removed, possibly followed by a re-grab."""


class TorrentBatchTooLarge(ValueError):
    """The new hashes cannot fit even when all workers are idle."""


MOUNTED_TIMEOUT = 7
MOUNTED_BODY_LIMIT = 1024
MOUNTED_CAPACITY = 8
MOUNTED_OUTCOMES = ("sampled", "busy", "unavailable", "timeout", "mismatch")
MOUNTED_REASONS = ("playback_guard", "missing_header", "helper_failure")


def mounted_header(target):
    """Ask Core for one mounted sample. Only a fixed outcome or reason may leave here."""
    try:
        headers = flodni_auth()
        base = urllib.parse.urlsplit(FLODNI_URL)
        if (
            not headers
            or base.scheme not in ("http", "https")
            or not base.hostname
            or base.username is not None
            or base.query
            or base.fragment
        ):
            return "unavailable"
        req = urllib.request.Request(
            FLODNI_URL.rstrip("/") + "/api/library/readiness",
            data=json.dumps(target, ensure_ascii=False).encode(),
            headers={"Content-Type": "application/json", **headers},
        )
        deadline = time.monotonic() + MOUNTED_TIMEOUT
        with HTTP.open(req, timeout=MOUNTED_TIMEOUT) as response:
            if response.status != 200:
                return "unavailable"
            lengths = response.headers.get_all("Content-Length", [])
            if lengths and (
                len(lengths) != 1
                or not re.fullmatch("[0-9]+", lengths[0])
                or int(lengths[0]) > MOUNTED_BODY_LIMIT
                or "Transfer-Encoding" in response.headers
            ):
                return "unavailable"
            raw = _bounded_body(response, deadline, MOUNTED_BODY_LIMIT)
            if lengths and len(raw) != int(lengths[0]):
                return "unavailable"
            reasons = response.headers.get_all("X-Flodni-Readiness-Reason", [])
        result = json.loads(raw.decode(), object_pairs_hook=unique_fields)
        if (
            isinstance(result, dict)
            and len(result) == 1
            and result.get("outcome") in MOUNTED_OUTCOMES
        ):
            if (
                result["outcome"] == "unavailable"
                and len(reasons) == 1
                and reasons[0] in MOUNTED_REASONS
            ):
                return reasons[0]
            return result["outcome"]
    except urllib.error.HTTPError as error:
        error.close()
    except urllib.error.URLError as error:
        if isinstance(error.reason, TimeoutError):
            return "timeout"
    except TimeoutError:
        return "timeout"
    except (
        OSError,
        ValueError,
        http.client.HTTPException,
        RecursionError,
        OverflowError,
    ):
        return "unavailable"
    return "unavailable"


def mounted_targets(job, files):
    # Keep only the validated physical mapping, never a staging alias
    # or unrelated fields from the upstream add response.
    return (
        {
            "hash": job["hash"],
            "file_index": file["file_index"],
            "size": file["size"],
            "fuse_path": file["fuse_path"],
        }
        for file in files
    )


def mounted_sample(target):
    try:
        outcome = mounted_header(target)
        if outcome in MOUNTED_REASONS:
            return "unavailable", outcome
        return (outcome if outcome in MOUNTED_OUTCOMES else "unavailable"), None
    except Exception:  # noqa: BLE001 - never expose input or lose a worker
        return "unavailable", None


class MountedWorkers:
    """Two workers share eight job slots. Requeue a pack after each file."""

    def __init__(self):
        self.queue = queue.Queue(maxsize=MOUNTED_CAPACITY)
        self.workers = [
            threading.Thread(target=self._run, daemon=True) for _ in range(2)
        ]

    def __enter__(self):
        try:
            for worker in self.workers:
                worker.start()
        except RuntimeError:
            self.queue.shutdown(immediate=True)
            raise
        return self

    def __exit__(self, *_):
        self.queue.shutdown(immediate=True)
        for worker in self.workers:
            worker.join(0.5)


class MountedChecks(MountedWorkers):
    def __init__(self, require_current, on_result, on_done=None):
        super().__init__()
        self.require_current = require_current
        self.on_result = on_result
        self.on_done = on_done
        self.slots = threading.BoundedSemaphore(MOUNTED_CAPACITY)

    def submit(self, job, files):
        if not self.slots.acquire(blocking=False):
            return False
        try:
            targets = deque(mounted_targets(job, files))
            self.queue.put_nowait((job, targets))
        except Exception:
            self.slots.release()
            raise
        return True

    def _run(self):
        while True:
            try:
                job, targets = self.queue.get()
            except queue.ShutDown:
                return
            requeued = False
            try:
                self.require_current(job)
                outcome, _ = mounted_sample(targets.popleft())
                self.require_current(job)
                if outcome == "sampled" and targets:
                    self.queue.put_nowait((job, targets))
                    requeued = True
                else:
                    self.on_result(job, outcome)
            except (FilingCancelled, queue.ShutDown):
                continue
            finally:
                if not requeued:
                    self.slots.release()
                    if self.on_done:
                        self.on_done(job)
                self.queue.task_done()


MOUNTED_DELAY = 60
MOUNTED_DELAYED_LIMIT = MOUNTED_CAPACITY // 2


class MountedObserver(MountedWorkers):
    """The store lock protects row identity, scheduling and process counters."""

    def __init__(self, store, clock=time.monotonic):
        super().__init__()
        self.store = store
        self.clock = clock
        self.closed = False
        self.pending = 0
        self.delayed = {}
        self.counts = {
            f"{phase}_{result}": 0
            for phase in ("first", "followup")
            for result in ("attempts", *MOUNTED_OUTCOMES)
        }
        self.counts.update(refused=0, followup_skipped=0)
        # Keep mounted_activity unchanged for older, strict Dashboard readers.
        self.details = {
            f"{phase}_{key}": 0
            for phase in ("first", "followup")
            for key in (*MOUNTED_REASONS, "discarded")
        }

    def __exit__(self, *_):
        with self.store.lock:
            self.closed = True
            self.delayed.clear()
            self.pending = 0
        super().__exit__()

    def current(self, job):
        return self.store.torrents.get(job["hash"]) is job

    def increment(self, key):
        counters = self.details if key in self.details else self.counts
        counters[key] = min((1 << 53) - 1, counters[key] + 1)

    def snapshot_locked(self):
        if self.closed:
            return None
        return {
            **self.counts,
            "pending": self.pending,
            "delayed": len(self.delayed),
            "limit": MOUNTED_CAPACITY,
            "delay_seconds": MOUNTED_DELAY,
        }

    def cancel_locked(self, key):
        # A waiting pass has no worker. Queued and in-flight passes are
        # discarded by their own turn, even on a re-grab of the same hash.
        if self.delayed.pop(key, None) is not None:
            self.increment("followup_discarded")
            self.pending -= 1

    def submit(self, job, files):
        targets = tuple(mounted_targets(job, files))
        with self.store.lock:
            if self.closed or not self.current(job):
                raise FilingCancelled
            if self.pending >= MOUNTED_CAPACITY:
                self.increment("refused")
                return False
            self.queue.put_nowait((job, targets, 0, "first"))
            self.pending += 1
        return True

    def tick(self):
        # The next idle queue wait ends on new work, shutdown or the earliest
        # due time. Check due work before every turn, even under steady load.
        with self.store.lock:
            now = self.clock()
            for key, (due, job, targets) in list(self.delayed.items()):
                if not self.current(job):
                    self.cancel_locked(key)
                elif due <= now:
                    del self.delayed[key]
                    self.queue.put_nowait((job, targets, 0, "followup"))
            if self.delayed:
                return min(due - now for due, _, _ in self.delayed.values())
        return None

    def _run(self):
        while True:
            try:
                job, targets, index, phase = self.queue.get(timeout=self.tick())
            except queue.Empty:
                continue
            except queue.ShutDown:
                return
            try:
                self.turn(job, targets, index, phase)
            finally:
                self.queue.task_done()

    def turn(self, job, targets, index, phase):
        with self.store.lock:
            if self.closed:
                return
            if not self.current(job):
                self.increment(phase + "_discarded")
                self.pending -= 1
                return
            if index == 0:
                self.increment(phase + "_attempts")
        outcome, reason = mounted_sample(targets[index])
        with self.store.lock:
            if self.closed:
                return
            if not self.current(job):
                self.increment(phase + "_discarded")
                self.pending -= 1
                return
            if outcome == "sampled" and index + 1 < len(targets):
                self.queue.put_nowait((job, targets, index + 1, phase))
                return
            self.increment(phase + "_" + outcome)
            if reason:
                self.increment(phase + "_" + reason)
            self.pending -= 1
            if phase == "first" and outcome in ("busy", "unavailable", "timeout"):
                if len(self.delayed) < MOUNTED_DELAYED_LIMIT:
                    self.delayed[job["hash"]] = (
                        self.clock() + MOUNTED_DELAY,
                        job,
                        targets,
                    )
                    self.pending += 1
                else:
                    self.increment("followup_skipped")
        label = "observation" if phase == "first" else "follow-up"
        verdict = "sampled" if outcome == "sampled" else "inconclusive_" + outcome
        with contextlib.suppress(OSError):
            log(f"Torrent mounted {label}: {verdict}")


READINESS_WINDOW = 1800
READINESS_PASS = 120
READINESS_DELAYS = (15, 30, 60, 120, 240, 480, 480, 315, READINESS_WINDOW)
READINESS_FIELDS = {"file_index", "size", "fuse_path", "season", "episode"}


def valid_readiness(job, now):
    """Revalidate the complete pending row before trusting saved paths or timers."""
    plan = job.get("readiness")
    if (
        job.keys()
        != {
            "hash",
            "name",
            "category",
            "state",
            "progress",
            "size",
            "added_on",
            "message",
            "readiness",
        }
        or job["state"] != "checkingDL"
        or not isinstance(job["name"], str)
        or job["message"] != ""
        or type(job["added_on"]) is not int
        or type(job["progress"]) is not int
        or job["progress"] != 0
        or type(job["size"]) is not int
        or not 0 < job["size"] < 2**63
        or not isinstance(plan, dict)
        or plan.keys()
        != {
            "hash",
            "type",
            "files",
            "season",
            "episode",
            "aliases",
            "attempt",
            "started",
            "due",
            "expires",
        }
        or any(
            type(plan[k]) is not int for k in ("attempt", "started", "due", "expires")
        )
        or not isinstance(plan["aliases"], dict)
    ):
        return False
    attempt, started, expires = plan["attempt"], plan["started"], plan["expires"]
    origin = expires - READINESS_WINDOW
    if (
        not 0 <= job["added_on"] <= origin <= now < expires
        or not 0 <= attempt <= len(READINESS_DELAYS)
        or (not attempt and (started != 0 or plan["due"] != origin))
        or (
            attempt
            and (
                not origin <= started <= now
                or plan["due"] != min(expires, started + READINESS_DELAYS[attempt - 1])
            )
        )
        or (
            plan["type"] == "movie"
            and (plan["season"] is not None or plan["episode"] is not None)
        )
        or torrent_readiness(job, plan, season=plan["season"], episode=plan["episode"])
        != "mapped_unread"
        or job["size"] != sum(f["size"] for f in plan["files"])
    ):
        return False
    originals = {Path(f["fuse_path"]).name: f for f in plan["files"]}
    if any(f.keys() - READINESS_FIELDS for f in plan["files"]):
        return False
    episodes = {(f.get("season", 0), f.get("episode")) for f in plan["files"]}
    for name, alias in plan["aliases"].items():
        file = originals.get(name)
        if (
            not file
            or not isinstance(alias, str)
            or alias in originals
            or len(alias) > 255
            or not matches_torrent_link(job, alias, file["fuse_path"])
            or len(alias.encode()) > 255
        ):
            return False
        numbers = source_episode_numbers(alias)
        if not numbers or any((numbers[0], e) in episodes for e in numbers[2]):
            return False
        episodes.update((numbers[0], e) for e in numbers[2])
    return True


class ReadinessGate:
    """The journal owns retry timing. Only one live pass per hash may publish."""

    def __init__(self, store):
        self.store = store
        self.active = {}
        self.checks = MountedChecks(self.require_current, self.result, self.finished)
        self.stopping = threading.Event()
        self.thread = threading.Thread(target=self.run, daemon=True)

    def run(self):
        while not self.stopping.is_set():
            self.tick()
            self.stopping.wait(1)

    def close(self):
        self.stopping.set()
        self.thread.join(1)

    def tick(self):
        # Expire even if both readers are still blocked. Admission, cancellation
        # and a new durable attempt all serialize on the same row identity.
        with self.store.outcomes.updating(self.store.lock):
            now = int(time.time())
            for key, job in self.store.torrents.items():
                if self.store.paused:
                    return
                plan = job.get("readiness")
                if job["state"] != "checkingDL" or not plan:
                    continue
                if now >= plan["expires"]:
                    self.store.hold_locked(job)
                    continue
                if (
                    key in self.active
                    or now < plan["due"]
                    or plan["attempt"] >= len(READINESS_DELAYS)
                    or len(self.active) >= MOUNTED_CAPACITY
                ):
                    continue
                delay = READINESS_DELAYS[plan["attempt"]]
                plan = {
                    **plan,
                    "started": now,
                    "attempt": plan["attempt"] + 1,
                    "due": min(now + delay, plan["expires"]),
                }
                row = LiveJob({**job, "readiness": plan}, job)
                try:
                    self.store.persist(key, row)
                except OSError:
                    log("Torrent readiness attempt could not be saved")
                    continue
                self.store.outcomes.advance(key, job, row)
                self.active[key] = row, time.monotonic() + READINESS_PASS
                if not self.checks.submit(row, plan["files"]):
                    del self.active[key]

    def fresh(self, job):
        # Caller holds the store lock. A retry or a re-grab invalidates the
        # entire pass, including successful samples of individual pack members.
        key = job["hash"]
        row, deadline = self.active.get(key, (None, 0))
        plan = job["readiness"]
        return (
            not self.stopping.is_set()
            and not self.store.paused
            and self.store.torrents.get(key) is row is job
            and time.monotonic() < deadline
            and plan["started"]
            <= time.time()
            < min(plan["expires"], plan["started"] + READINESS_PASS)
        )

    def require_current(self, job):
        with self.store.lock:
            if not self.fresh(job):
                raise FilingCancelled

    def finished(self, job):
        with self.store.lock:
            del self.active[job["hash"]]

    def result(self, job, outcome):
        if outcome != "sampled":
            log("Torrent readiness inconclusive")
            return
        plan = job["readiness"]
        try:
            self.store.complete(job, plan["files"], plan["aliases"], verified=True)
        except (OSError, ValueError):
            log("Torrent readiness publication unavailable")


def torrent_text(value):
    return isinstance(value, str) and not re.search(
        r"[\x00-\x1f\x7f-\x9f\ud800-\udfff]", value
    )


def torrent_component(value):
    return (
        torrent_text(value)
        and value not in ("", ".", "..")
        and "/" not in value
        and len(value.encode()) <= 255
    )


def torrent_integer(value):
    return type(value) is int and 0 <= value < 2**63


def torrent_file_size(files):
    if not isinstance(files, list) or not files:
        raise ValueError("invalid torrent files")
    names = set()
    total = 0
    for entry in files:
        if (
            not isinstance(entry, dict)
            or entry.keys() != {"name", "size"}
            or not torrent_component(entry["name"])
            or "\\" in entry["name"]
            or entry["name"] in names
            or not torrent_integer(entry["size"])
        ):
            raise ValueError("invalid torrent file")
        names.add(entry["name"])
        total += entry["size"]
    if not torrent_integer(total):
        raise ValueError("invalid torrent size")
    return total


def valid_torrent_row(key, job):
    identity = {"hash", "name", "category", "state"}
    if (
        not isinstance(job, dict)
        or not identity <= job.keys()
        or not re.fullmatch("[a-f0-9]{40}", key)
        or job["hash"] != key
        or not torrent_text(job["name"])
        or not isinstance(job["category"], str)
        or job["category"] not in CATEGORIES
        or not torrent_text(job.get("message", ""))
    ):
        return False
    state = job["state"]
    fields = identity | {"progress", "size", "added_on"}
    if state == "stoppedUP":
        staged = {"content_path", "files"}
        if not staged <= job.keys() or not isinstance(job["content_path"], str):
            return False
        folder = Path(job["content_path"])
        # A literal backslash in an old display-derived folder is a POSIX
        # filename character. Still require one exact child of this category.
        if (
            folder.parent != LINK_ROOT / job["category"]
            or str(folder) != job["content_path"]
            or not torrent_component(folder.name)
        ):
            return False
        size = torrent_file_size(job["files"])
        # Early shared folders have no progress, size or timestamps. Later
        # journals include progress but may omit the completion time and message.
        if job.keys() == identity | staged:
            return True
        if (
            job.keys() - (fields | staged | {"message", "completion_on"})
            or job.get("size") != size
            or not torrent_integer(job.get("completion_on", 0))
        ):
            return False
    else:
        fields.add("message")
        if state not in ("metaDL", "error", "checkingDL", "stoppedDL"):
            return False
        if job.keys() - fields and not (
            state == "checkingDL" and job.keys() == fields | {"readiness"}
        ):
            return False
    return (
        fields <= job.keys()
        and torrent_integer(job["size"])
        and torrent_integer(job["added_on"])
        and type(job["progress"]) is int
        and job["progress"] == int(state == "stoppedUP")
    )


def finite_number(raw):
    number = float(raw)
    if not math.isfinite(number):
        raise ValueError("invalid journal number")
    return number


def load_torrents(path):
    try:
        data = read_journal(path)
    except FileNotFoundError:
        return {}
    return parse_torrents(data)


def parse_torrents(data):
    rows = json.loads(
        data.decode(),
        object_pairs_hook=unique_fields,
        parse_constant=finite_number,
        parse_float=finite_number,
    )
    if not isinstance(rows, dict) or not all(
        valid_torrent_row(key, job) for key, job in rows.items()
    ):
        raise ValueError("invalid torrent journal")
    return rows


LEGACY_INTERRUPTED = "interrupted by a restart; grab it again"
TORRENT_INTERRUPTED = "Interrupted by restart. Review filing."
TORRENT_HELD = "Torrent readiness unconfirmed. Review manually."


def recovery_reserve(rows):
    # Pending jobs have an empty message. Both replacement states are one
    # byte shorter. Dropping a saved readiness plan already frees more space
    # than the hold message needs.
    reserve = 0
    for row in rows.values():
        if row.get("state") == "metaDL":
            reserve += len(TORRENT_INTERRUPTED) - 1
        elif row.get("state") == "checkingDL" and "readiness" not in row:
            reserve += len(TORRENT_HELD) - 1
    return reserve


class Store(JobJournal):
    """The bridge's torrents, persisted as JSON; every access holds the lock."""

    def __init__(self, path, *, recover=True):
        self.path = path
        self.lock = threading.Lock()
        self.torrents = load_torrents(path)
        self.outcomes = JournalOutcomes()
        self.pending = {}
        self.running = set()
        self.last_category = None
        self.workers = 0
        self.readiness = None
        self.gate = ReadinessGate(self) if TORRENT_READINESS == "enforce" else None
        if recover:
            self.recover()

    def recover(self):
        self.require_writable()
        interrupted = Counter()
        pending = 0
        for key, t in self.torrents.items():
            if t["state"] in ("checkingDL", "stoppedDL"):
                if (
                    self.gate
                    and pending < MOUNTED_CAPACITY
                    and valid_readiness(t, int(time.time()))
                ):
                    pending += 1
                else:
                    self.torrents[key] = self.held(t)
            if t["state"] == "metaDL":  # a filing cut short by a restart
                interrupted[t["category"]] += 1
                t["state"], t["message"] = "error", TORRENT_INTERRUPTED
            elif t["state"] == "error" and t["message"] == LEGACY_INTERRUPTED:
                t["message"] = TORRENT_INTERRUPTED
        self.save()
        for category, n in interrupted.items():
            count(category, interrupted=n)

    def save(self, rows=None, *, guard=None):
        if rows is None:
            rows = self.torrents
        limit = AUDIT_MAX_BYTES - recovery_reserve(rows)
        try:
            self.publish("Torrent", rows, indent=1, guard=guard, limit=limit)
        except JournalPublished:
            # Guarded readiness writes keep the old row until the rename.
            self.torrents = rows
            self.pending.clear()
            raise

    def commit(self, rows):
        """Restore the old rows only if the replacement never became visible."""
        self.require_writable()
        previous = self.torrents
        self.torrents = rows
        try:
            self.save()
        except JournalPublished:
            raise
        except Exception:
            self.torrents = previous
            raise

    def persist(self, info_hash, row):
        rows = self.torrents.copy()
        if row is None:
            del rows[info_hash]
        else:
            rows[info_hash] = row
        self.commit(rows)
        if self.readiness is not None:
            self.readiness.cancel_locked(info_hash)

    @staticmethod
    def new_job(info_hash, name, category):
        return {
            "hash": info_hash,
            "name": name,
            "category": category,
            "state": "checkingDL" if TORRENT_READINESS == "enforce" else "metaDL",
            "progress": 0,
            "size": 0,
            "added_on": int(time.time()),
            "message": "",
        }

    def claim(self, grabs, category, received=...):
        if received is ...:
            received = import_clock()
        admitted, owner = self._claim(grabs, category, received)
        # One warning per accepted add, outside the journal lock. Only two
        # categories are supported, so all cross-category duplicates share an owner.
        if admitted and category in CATEGORIES and owner in CATEGORIES:
            log(
                f"Torrent category warning. {category} requested a torrent owned by {owner}. "
                "No new job was queued for this duplicate. "
                "Check the unfiltered torrent list and client categories."
            )
        return admitted

    def _claim(self, grabs, category, received):
        """Reserve the whole request and report any duplicate's other category."""
        owner = None
        with (
            submission(category, len(grabs)) as delta,
            self.outcomes.updating(self.lock),
        ):
            self.require_writable()
            batch = {}
            retries = 0
            outstanding = len(self.running) + len(self.pending)
            for info_hash, name, data, magnet in grabs:
                existing = self.torrents.get(info_hash)
                if existing and existing["state"] != "error":
                    if existing["category"] != category:
                        owner = existing["category"]
                    continue
                if info_hash in batch:
                    continue
                if len(batch) >= FILING_CAPACITY:
                    raise TorrentBatchTooLarge
                if (
                    existing
                    and existing["category"] == category
                    and info_hash not in self.outcomes.pending
                ):
                    retries += 1
                batch[info_hash] = (
                    LiveJob(self.new_job(info_hash, name, category)),
                    data,
                    magnet,
                )
            if not batch:
                delta.update(deduplicated_posts=1, deduplicated_items=len(grabs))
                return True, owner
            if (
                self.gate
                and sum(t["state"] == "checkingDL" for t in self.torrents.values())
                + len(batch)
                > MOUNTED_CAPACITY
            ):
                delta["saturated"] += 1
                log("Torrent readiness capacity exhausted")
                return False, None
            if outstanding + len(batch) > FILING_CAPACITY:
                delta["saturated"] += 1
                log("Torrent filing capacity exhausted")
                return False, None

            # Start before publishing. Workers cannot take a job until this
            # lock is released, including when a start or journal write fails.
            runnable = self.running | self.pending.keys() | batch.keys()
            while self.workers < min(FILING_WORKERS, len(runnable)):
                try:
                    threading.Thread(target=self.drain, args=(), daemon=True).start()
                except RuntimeError:
                    delta["admission_failed"] += 1
                    log("Torrent filing worker unavailable")
                    return False, None
                self.workers += 1
            with self.admitting(batch.keys()):
                self.commit(self.torrents | {h: item[0] for h, item in batch.items()})
                admission = received, import_clock()
            self.pending.update(batch)
            for key, (job, _, _) in batch.items():
                job.admission = admission
                self.outcomes.unstaged[key] = job
            delta.update(
                jobs=len(batch),
                retries=retries,
                deduplicated_items=len(grabs) - len(batch),
            )
        # Sonarr timestamps the grab after the add response, in whole UTC
        # seconds. Separate it from any earlier grab in the claim second.
        # Sleep once outside the lock, capped even if the wall clock moved.
        if category == "sonarr-cloud":
            latest = max(job["added_on"] for job, _, _ in batch.values())
            delay = latest + 1 - time.time()
            if delay > 0:
                time.sleep(min(delay, 1))
        return True, owner

    def next_pending_locked(self):
        # Admission bounds this scan to eight entries. Keep the oldest
        # runnable fallback so a single category can use every free worker.
        first = None
        for key, (job, _, _) in self.pending.items():
            if key in self.running:
                # A removed job may still be making its upstream call.
                continue
            if TORRENT_FAIRNESS == "0" or job["category"] != self.last_category:
                return key
            if first is None:
                first = key
        return first

    def drain(self):
        while True:
            with self.lock:
                info_hash = self.next_pending_locked()
                if info_hash is None:
                    self.workers -= 1
                    return
                job, data, magnet = self.pending.pop(info_hash)
                self.running.add(info_hash)
                self.last_category = job["category"]
            try:
                file_torrent(self, job, data, magnet)
            except Exception:  # noqa: BLE001 - keep the queue moving without exposing input
                fail_torrent(self, job, "filing worker failed")
            finally:
                with self.lock:
                    self.running.remove(info_hash)

    @classmethod
    def held(cls, job):
        held = cls.new_job(job["hash"], job["name"], job["category"])
        size = job.get("size")
        if type(size) is int and 0 < size < 2**63:
            held["size"] = size
        held.update(
            state="stoppedDL",
            added_on=job["added_on"],
            message=TORRENT_HELD,
        )
        return held

    def hold_locked(self, job):
        key = job["hash"]
        if self.paused or self.torrents.get(key) is not job:
            return
        self.outcomes.unstaged.pop(key, None)
        held = LiveJob(self.held(job), job)
        try:
            self.persist(key, held)
        except JournalPublished:
            return
        except OSError:
            self.torrents[key] = held
            log("Torrent readiness hold could not be saved")
        log("Torrent readiness held")

    def defer(self, job, answer, payload, aliases):
        season, episode = payload.get("season"), payload.get("episode")
        if (
            torrent_readiness(job, answer, season=season, episode=episode)
            != "mapped_unread"
        ):
            raise ValueError("unconfirmed torrent mapping")
        now = int(time.time())
        plan = {
            "hash": answer["hash"],
            "type": answer["type"],
            "season": season,
            "episode": episode,
            "files": [
                {k: v for k, v in f.items() if k in READINESS_FIELDS}
                for f in answer["files"]
            ],
            "aliases": aliases or {},
            "attempt": 0,
            "started": 0,
            "due": now,
            "expires": now + READINESS_WINDOW,
        }
        row = LiveJob(
            {**job, "readiness": plan, "size": sum(f["size"] for f in plan["files"])},
            job,
        )
        if not valid_readiness(row, now):
            raise ValueError("invalid torrent readiness")
        with self.outcomes.updating(self.lock):
            if not self.paused and self.torrents.get(job["hash"]) is job:
                self.persist(job["hash"], row)
                self.outcomes.advance(job["hash"], job, row)

    def complete(self, job, files, aliases=None, *, verified=False):
        info_hash = job["hash"]
        paths = [f["fuse_path"] for f in files]
        aliases = aliases or {}
        entries = [
            {"name": aliases.get(name, name), "size": int(file.get("size") or 0)}
            for name, file in zip(
                (Path(path).name for path in paths), files, strict=True
            )
        ]
        size = torrent_file_size(entries)
        with self.outcomes.updating(self.lock):
            # Row identity distinguishes a re-grab of the same hash.
            if self.paused or self.torrents.get(info_hash) is not job:
                return False
            if job["state"] in ("checkingDL", "stoppedDL") and (
                not verified or not self.gate or not self.gate.fresh(job)
            ):
                return False
            self.outcomes.unstaged.pop(info_hash, None)
            with stage_torrent(job, paths, aliases=aliases) as folder:
                completed = LiveJob(
                    {
                        **job,
                        "state": "stoppedUP",
                        "progress": 1,
                        "size": size,
                        "content_path": str(folder),
                        "completion_on": int(time.time()),
                        "files": entries,
                        "message": "",
                    },
                    job,
                )
                if verified:
                    completed.pop("readiness")
                    # Keep the original row current through serialization so
                    # the last check before the atomic rename sees its identity.
                    rows = self.torrents | {info_hash: completed}
                    self.save(rows, guard=lambda: self.gate.fresh(job))
                    self.torrents = rows
                else:
                    self.persist(info_hash, completed)
                completed.staged = import_clock()
        if verified:
            log("Torrent readiness verified")
        count(job["category"], staged=1)
        return completed

    def fail(self, job, reason):
        info_hash = job["hash"]
        with self.outcomes.updating(self.lock):
            if self.paused or self.torrents.get(info_hash) is not job:
                return False
            self.outcomes.unstaged.pop(info_hash, None)
            failed = LiveJob({**job, "state": "error", "message": reason}, job)
            try:
                self.persist(info_hash, failed)
            except JournalPublished:
                raise
            except OSError:
                # The worker is finished. Allow a new claim even if the journal
                # still has to recover this interrupted grab on restart.
                self.torrents[info_hash] = failed
                self.outcomes.pending[info_hash] = failed, "failed"
                raise
        count(job["category"], failed=1)
        return True

    def require_current(self, job):
        # A re-grab can match every field of a removed row, including its hash.
        with self.lock:
            if self.paused or self.torrents.get(job["hash"]) is not job:
                raise FilingCancelled

    def get(self, info_hash):
        with self.lock:
            t = self.torrents.get(info_hash)
            return dict(t) if t else None

    def all(self):
        with self.lock:
            return [dict(t) for t in self.torrents.values()]

    def remove(self, info_hash, *, delete_files=False):
        observer = Bridge.history
        cutoff = time.time() if observer else None
        with contextlib.ExitStack() as removed, self.outcomes.updating(self.lock):
            self.require_writable()
            job = self.torrents.get(info_hash)
            if job is None:
                return
            receipt = self.receipt("Torrent", info_hash, job)
            self.persist(info_hash, None)
            self.outcomes.removed(info_hash, job)
            # Notify only after the lock is released, including early exits
            # from staging cleanup. A failed journal write never registers.
            if observer:
                removed.callback(observer.removed, job, observed_at=cutoff, **receipt)
            self.pending.pop(info_hash, None)
            if not delete_files or not job.get("content_path"):
                return
            folder = Path(job["content_path"])
            if any(
                folder == Path(row["content_path"])
                for row in self.torrents.values()
                if row.get("content_path")
            ):
                return  # A legacy folder can be shared by active rows.
            try:
                unlink_torrent_folder(job, folder)
            except OSError:
                log("Torrent removed; staging cleanup incomplete")


def safe_name(name):
    """A single path component for a torrent's symlink folder."""
    name = re.sub(r"[/\x00]", "_", name).strip().lstrip(".")
    return name[:200] or "torrent"


@contextlib.contextmanager
def open_directory(path, *, parent=None):
    fd = os.open(path, os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
    try:
        yield fd
    finally:
        os.close(fd)


@contextlib.contextmanager
def staging_category(category, *, create=False):
    if category not in CATEGORIES and category not in USENET_CATEGORIES:
        raise ValueError("invalid staging category")
    with open_directory(LINK_ROOT) as root:
        if create:
            with contextlib.suppress(FileExistsError):
                os.mkdir(category, dir_fd=root)
        with open_directory(category, parent=root) as fd:
            yield fd


def remove_empty_directory(name, parent):
    with contextlib.suppress(OSError):  # Leave a directory that still has files.
        os.rmdir(name, dir_fd=parent)


def link_targets(fuse_paths):
    targets = {}
    for fuse_path in fuse_paths:
        path = Path(fuse_path)
        if (
            path.is_absolute()
            or not path.parts
            or ".." in path.parts
            or "\x00" in fuse_path
            or path.name in targets
        ):
            raise ValueError("Flodni returned an unsafe or duplicate staging target")
        targets[path.name] = f"{CLOUD_ROOT}/{fuse_path}"
    return targets


@contextlib.contextmanager
def stage_torrent(job, paths, *, aliases=None):
    targets = link_targets(paths)
    if aliases:
        targets = {aliases.get(name, name): target for name, target in targets.items()}
    title = safe_name(job["name"]).encode()[:200].decode(errors="ignore")
    name = f"{title}.{uuid.uuid4().hex}"
    category = job["category"]
    with staging_category(category, create=True) as parent:
        os.mkdir(name, dir_fd=parent)
        try:
            with open_directory(name, parent=parent) as fd:
                created = {}
                try:
                    for link, target in targets.items():
                        os.symlink(target, link, dir_fd=fd)
                        created[link] = target
                    yield LINK_ROOT / category / name
                except JournalPublished:
                    # The visible completed row already owns these links.
                    raise
                except Exception:
                    for link, target in created.items():
                        with contextlib.suppress(OSError):
                            if os.readlink(link, dir_fd=fd) == target:
                                os.unlink(link, dir_fd=fd)
                    raise
        except JournalPublished:
            raise
        except Exception:
            remove_empty_directory(name, parent)
            raise


def matches_torrent_link(job, name, relative):
    path = Path(relative)
    if path.is_absolute() or ".." in path.parts:
        return False
    if path.name == name:
        return True
    if (
        job["category"] != "sonarr-cloud"
        or path.parts[:1] != ("tv",)
        or relative != str(path)
    ):
        return False
    stub = FUSE_EPISODE.fullmatch(path.name)
    if not stub or stub["hash"] != job["hash"][:8]:
        return False
    suffix = name.removeprefix(stub["stem"]).removesuffix(stub["tail"])
    if not re.fullmatch(r"(?:E[0-9]{2,3})+", suffix):
        return False
    extra = [int(value) for value in re.findall(r"[0-9]+", suffix)]
    first = int(stub["episode"])
    return (
        first > 0
        and all(number == first + offset for offset, number in enumerate(extra, 1))
        and name == episode_link_name(stub, extra)
    )


def unlink_torrent_folder(job, folder):
    """Remove only documented file links in the job's own staging category."""
    category = job["category"]
    if category not in CATEGORIES or folder.parent != LINK_ROOT / category:
        return
    if folder.name == "..":
        return
    with contextlib.suppress(FileNotFoundError), staging_category(category) as parent:
        with open_directory(folder.name, parent=parent) as fd:
            for entry in job.get("files", []):
                name = entry["name"]
                if name in ("", ".", "..") or Path(name).name != name or "\x00" in name:
                    continue
                try:
                    target = os.readlink(name, dir_fd=fd)
                except OSError:
                    continue
                relative = target.removeprefix(f"{CLOUD_ROOT}/")
                if relative != target and matches_torrent_link(job, name, relative):
                    os.unlink(name, dir_fd=fd)
        remove_empty_directory(folder.name, parent)


def file_torrent(store, job, torrent, magnet):
    """File one grab into Flodni and mark it complete, or failed with a reason."""
    info_hash = job["hash"]
    try:
        app = CATEGORIES[job["category"]]
        name = job["name"]
        trackers, public = (), False
        info = None
        if torrent is not None:
            parsed_hash, info, trackers, privacy = read_torrent(torrent)
            if parsed_hash != info_hash:
                raise ValueError("torrent info hash mismatch")
            # Only an explicit integer 0 authorizes extra tracker contact.
            public = privacy == 0
        if public and PUBLIC_TRACKERS:
            seeders = public_seeders(info_hash)
            if seeders is not None and seeders < MIN_PUBLIC_SEEDERS:
                # Reported as an error, the app blocklists the release and takes its next.
                message = f"only {seeders} seeders on the open trackers (need {MIN_PUBLIC_SEEDERS})"
                fail_torrent(store, job, message, rejected=True)
                return
        payload = {
            "hash": info_hash,
            "release_title": name,
            "metadata_wait": PUBLIC_METADATA_WAIT if public else METADATA_WAIT,
            **library_request(
                app,
                info_hash,
                added_on=job.get("added_on"),
                release_title=name,
                info=info,
                check_current=lambda: store.require_current(job),
            ),
        }
        if torrent is not None:
            payload["magnet"] = own_trackers_magnet(info_hash, trackers, name)
            if public:
                payload["magnet"] = with_public_trackers(payload["magnet"])
            payload["torrent_file"] = base64.b64encode(torrent).decode()
            if len(json.dumps(payload)) > LIBRARY_BODY_LIMIT:
                # Hand the .torrent to the engine first; the add finds its metadata there.
                boundary = uuid.uuid4().hex
                body = multipart_body(
                    {"save": "true", "title": name},
                    "release.torrent",
                    torrent,
                    boundary,
                )
                store.require_current(job)
                uploaded = request(
                    GOSTORM_URL + "/torrent/upload",
                    body,
                    {
                        "Content-Type": f"multipart/form-data; boundary={boundary}",
                        **flodni_auth(),
                    },
                    timeout=120,
                )
                if not isinstance(uploaded, dict) or uploaded.get("hash") != info_hash:
                    fail_torrent(
                        store,
                        job,
                        "GoStorm upload did not confirm the requested torrent",
                    )
                    return
                del payload["torrent_file"]
        else:
            payload["magnet"] = magnet
        store.require_current(job)
        ambiguous = False
        options = {"strict_json": True} if job["state"] == "checkingDL" else {}
        if TORRENT_READINESS == "mounted":
            # Preserve the decoder's last value for ordinary staging. Duplicate
            # fields anywhere in this response disqualify mounted evidence.
            def observed_fields(pairs):
                nonlocal ambiguous
                fields = dict(pairs)
                if len(fields) != len(pairs):
                    ambiguous = True
                return fields

            options["object_pairs_hook"] = observed_fields
        answer = request(
            FLODNI_URL + "/api/library/add",
            payload,
            flodni_auth(),
            timeout=330,
            **options,
        )
        files = [f for f in (answer or {}).get("files", []) if f.get("fuse_path")]
        if not files:
            raise ValueError("Flodni filed no video file")
        aliases = (
            torrent_episode_aliases(info, files, info_hash)
            if app == "sonarr" and info is not None
            else None
        )
        if job["state"] == "checkingDL":
            store.defer(job, answer, payload, aliases)
            return
        completed = store.complete(job, files, aliases)
    except FilingCancelled:
        return
    except urllib.error.HTTPError as err:
        err.close()
        fail_torrent(store, job, f"upstream HTTP {err.code}")
    except LookupError:
        fail_torrent(store, job, "grab history unavailable")
    except Exception:  # noqa: BLE001 - worker failures can contain private text
        fail_torrent(store, job, "filing or staging failed")
    else:
        if completed:
            log(f"Torrent filed ({len(files)} files)")
            if TORRENT_READINESS in ("observe", "mounted"):
                observe_torrent(
                    store, completed, None if ambiguous else answer, payload
                )


def observe_torrent(store, completed, answer, payload):
    """Validate the original response after commit. Never wait for a sample."""
    try:
        verdict = torrent_readiness(
            completed,
            answer,
            season=payload.get("season"),
            episode=payload.get("episode"),
        )
        if TORRENT_READINESS == "mounted" and verdict == "mapped_unread":
            if store.readiness is None:
                verdict = "inconclusive_unavailable"
            elif store.readiness.submit(completed, answer["files"]):
                return
            else:
                verdict = "inconclusive_busy"
    except FilingCancelled:
        return
    except Exception:  # noqa: BLE001 - never expose input or fail a staged job
        verdict = "inconclusive_unavailable"
    if TORRENT_READINESS == "observe":
        log(f"Torrent mapping observation: {verdict}")
    else:
        with contextlib.suppress(FilingCancelled):
            store.require_current(completed)
            log(f"Torrent mounted observation: {verdict}")


def fail_torrent(store, job, reason, *, rejected=False):
    if job["state"] == "checkingDL" and not rejected:
        with store.outcomes.updating(store.lock):
            store.hold_locked(job)
        return
    try:
        if store.fail(job, reason):
            log(f"Torrent failed: {reason}")
    except OSError:
        log("Torrent error state could not be saved")


# --- optional SABnzbd API for Radarr and Sonarr ---------------------------------------

USENET_TEMPORARY = "temporary Flodni or staging failure"
USENET_INTERRUPTED = "interrupted by restart"
USENET_REJECTED = "invalid or unsupported NZB"
USENET_QUEUE_STATES = ("Queued", "Paused")
# Each new Queued job has zero bytes and an empty message. Paused and
# Failed keep the same status length. Completed adds three bytes plus
# at most 20 more digits for the sum of 64 positive int64 file sizes.
USENET_QUEUE_RESERVE = max(
    len(USENET_TEMPORARY), len(USENET_INTERRUPTED), len(USENET_REJECTED), 3 + 20
)
NZB_LIMIT = 16 * 1024 * 1024
# Match Flodni internal/daemon/usenet.go and internal/usenet/rejection.go.
# Provider failures outside these terminal statuses stay on hold.
NZB_REJECTIONS = {
    400: (
        "Flodni rejected the NZB as invalid",
        {
            "nzb_body_unreadable": "Flodni could not read the NZB upload",
            "nzb_invalid": "NZB structure or metadata is invalid",
            "nzb_segment_gap": "NZB segment numbering has a gap",
            "manifest_layout": "The probed file layout cannot form a valid manifest",
        },
    ),
    413: (
        "Flodni rejected the NZB upload size",
        {"nzb_too_large": "NZB exceeds Flodni's upload size limit"},
    ),
    422: (
        "Flodni rejected the NZB as unsupported",
        {
            "nzb_subject_unsupported": "NZB subject does not identify a supported filename",
            "nzb_no_supported_video": "NZB contains no supported video or archive set",
            "nzb_password_layout": "NZB password metadata or layout is unsupported",
            "nzb_mixed_layout": "NZB mixes incompatible file layouts",
            "nzb_archive_volumes": "Archive volume numbering or set is unsupported",
            "boundary_geometry": "Article boundaries do not match the file layout",
            "boundary_video_signature": "Flodni could not verify the video signature",
            "plaintext_video_unverified": "Flodni could not verify the plaintext video",
            "archive_header": "Archive headers could not be verified",
            "archive_member": "Archive members do not match a supported video layout",
            "archive_compression": "Archive compression is unsupported",
            "archive_span": "Archive member byte ranges could not be verified",
            "archive_tail": "Archive ending could not be verified",
            "archive_encryption": "Archive encryption is unsupported",
            "archive_password_unavailable": "Required archive password or recovery key is unavailable",
            "archive_password_unverified": "Flodni could not verify the archive password",
            "archive_kdf_limit": "Archive key derivation exceeds Flodni's resource limit",
            "article_missing": "Provider confirmed a required article is missing",
        },
    ),
}

# A detail may refine only its own status-checked parent reason.
NZB_DETAILS = {
    "archive_header": {
        "signature": "The probed bytes do not start with a supported RAR signature",
        "truncated": "The probed bytes do not contain a complete RAR header",
        "checksum": "The RAR header checksum failed",
        "unsupported_flags": "The RAR header flags are unsupported",
        "volume_mismatch": "The RAR header does not match the expected volume position",
    },
    "nzb_no_supported_video": {
        "samples_only": "The only recognized video names are samples",
        "sidecars_only": "The NZB lists only recognized sidecars",
        "unknown_suffix": "The NZB includes an unrecognized file suffix",
        "opaque_or_ambiguous": "The NZB includes opaque or ambiguous filenames",
    },
}


USENET_JOB_LIMIT = 2
USENET_FOLDER_PREFIX = 12
NZB_REPLY_LIMIT = 128 * 1024
ACTIVITY_MAX = (1 << 53) - 1
ADMISSION_FILE = "admission.json"
ADMISSION_FLUSH = 30
ADMISSION_WINDOW = 256
ACTIVITY_EVENTS = (
    "retries",
    "refusals",
    "admission_unavailable",
    "invalid_upload",
    "upload_busy",
    "slots_busy",
    "admission_rejected",
    "article_missing",
    "core_busy",
    "core_timeout",
    "core_failure",
    "core_malformed",
    "core_storage",
    "provider_timeout",
    "provider_other",
    "staging_failure",
    "bridge_storage",
    "journal_failure",
    "worker_failure",
    "transport_failure",
)
ADMISSION_EVENTS = frozenset(
    (*ACTIVITY_EVENTS, "new_jobs", "deduplicated_posts", "refused_retries")
)


def admission_totals(days):
    totals = dict.fromkeys(ADMISSION_EVENTS, 0)
    for row in days.values():
        if not isinstance(row, dict) or not row:
            raise ValueError
        for key, n in row.items():
            if key not in totals or type(n) is not int or not 0 < n <= ACTIVITY_MAX:
                raise ValueError
            totals[key] = min(ACTIVITY_MAX, totals[key] + n)
        refused = (
            "admission_unavailable",
            "invalid_upload",
            "upload_busy",
            "slots_busy",
        )
        if (
            row.get("refused_retries", 0) > row.get("slots_busy", 0)
            or min(ACTIVITY_MAX, sum(row.get(k, 0) for k in refused))
            > row.get("refusals", 0)
            or row.get("bridge_storage", 0)
            > row.get("journal_failure", 0) + row.get("staging_failure", 0)
        ):
            raise ValueError
    return totals


class UsenetActivity(StatsWriter):
    """Process counters and bounded observations, independent of job recovery."""

    def __init__(self, directory=None):
        self.lock = threading.Lock()
        self.values = dict.fromkeys(
            (
                "slots_active",
                "slots_peak",
                "wait_ms",
                "wait_count",
                "probe_ms",
                "probe_count",
                *ACTIVITY_EVENTS,
            ),
            0,
        )
        self.samples = deque(maxlen=ADMISSION_WINDOW)
        self.directory = directory
        self.days = {}
        self.stamp = None
        self.dirty = self.degraded = False
        if directory is not None:
            try:
                days, self.stamp = read_stats(directory, ADMISSION_FILE)
                admission_totals(days)
                self.days = retained_days(days, stats_day())
                self.dirty = len(self.days) != len(days)
            except FileNotFoundError:
                pass
            except STATS_ERRORS:
                self.degrade()

    def degrade(self):
        with self.lock:
            self.degraded = True
        with contextlib.suppress(OSError, ValueError):
            log("Bridge admission statistics degraded")

    def record(self, **increments):
        # Never acquire a journal or semaphore or do I/O under this lock.
        changes = {
            k: n for k, n in increments.items() if k in ADMISSION_EVENTS and n > 0
        }
        day = stats_day().isoformat() if changes else None
        with self.lock:
            for name, amount in increments.items():
                if name in self.values:
                    self.values[name] = min(ACTIVITY_MAX, self.values[name] + amount)
            self.values["slots_peak"] = max(
                self.values["slots_peak"], self.values["slots_active"]
            )
            if increments.get("probe_count"):
                self.samples.append(
                    (
                        min(ACTIVITY_MAX, increments["wait_ms"]),
                        min(ACTIVITY_MAX, increments["probe_ms"]),
                    )
                )
            if changes and not self.degraded:
                # Replace whole rows so a writer or reader can keep a shallow copy.
                row = self.days.get(day, {}).copy()
                for key, n in changes.items():
                    row[key] = min(ACTIVITY_MAX, row.get(key, 0) + n)
                self.days[day] = row
                if len(self.days) > 30:
                    del self.days[min(self.days)]
                self.dirty = True

    def flush(self, directory=None):
        """One writer. Events arriving during replacement dirty the next batch."""
        try:
            with self.lock:
                if self.degraded:
                    return
                days = retained_days(self.days, stats_day())
                if not self.dirty and len(days) == len(self.days):
                    return
                self.days = days.copy()
                self.dirty = False
            self.stamp = replace_stats(
                self.directory if directory is None else directory,
                ADMISSION_FILE,
                days,
                self.stamp,
            )
        except STATS_ERRORS:
            self.degrade()

    def admission_snapshot(self):
        if self.directory is None or not self.lock.acquire(blocking=False):
            return None
        try:
            samples = tuple(self.samples)
            days = None if self.degraded else self.days.copy()
        finally:
            self.lock.release()
        today = stats_day()
        result = {
            "today": today.isoformat(),
            "days": 30,
            "window": ADMISSION_WINDOW,
            "samples": len(samples),
        }
        for index, name in enumerate(("wait", "probe")):
            values = sorted(pair[index] for pair in samples)
            for percentile in (95, 99):
                rank = (percentile * len(values) + 99) // 100
                result[f"{name}_p{percentile}_ms"] = values[rank - 1] if rank else None
        if days is not None:
            try:
                totals = admission_totals(retained_days(days, today))
                return result | {"status": "ok", "counts": totals}
            except (TypeError, ValueError):
                pass
        return result | {"status": "degraded", "counts": {}}

    def local_failure(self, operation, error):
        full = isinstance(error, OSError) and error.errno in (
            errno.ENOSPC,
            errno.EDQUOT,
        )
        self.record(bridge_storage=int(full), **{operation: 1})

    def snapshot(self):
        if not self.lock.acquire(blocking=False):
            return None
        try:
            return self.values | {"slots_limit": USENET_JOB_LIMIT}
        finally:
            self.lock.release()


class UnsupportedNZB(Exception):
    def __init__(self, message, *, missing=False):
        super().__init__(message)
        self.missing = missing


class TemporaryNZBError(OSError):
    """Only a status-checked, fixed cause crosses the transport boundary."""

    def __init__(self, reply):
        cause = {
            429: "core_busy",
            409: "core_storage",
            507: "core_storage",
            504: "core_timeout",
        }.get(reply.status, "core_failure")
        if reply.status in (502, 504):
            codes = reply.headers.get_all("X-Flodni-NZB-Failure", [])
            if len(codes) == 1 and codes[0] in ("provider_timeout", "provider_other"):
                cause = codes[0]
        self.cause = cause
        super().__init__(cause)


def usenet_ready(*, require_archive_key=False):
    """Verify configured limits and capability from the scoped bridge caller."""
    if os.environ.get("FLODNI_USENET_ENABLED") != "1":
        return False
    headers = flodni_auth()
    if not headers:
        return False
    try:
        connections = int(os.environ["FLODNI_USENET_CONNECTIONS"])
        quota = int(os.environ["FLODNI_USENET_CATALOG_QUOTA_BYTES"])
        if not (
            (2 <= connections <= 8 or connections == 12) and 1 <= quota <= 2147483648
        ):
            return False
        url = urllib.parse.urlsplit(FLODNI_URL)
        client = (
            http.client.HTTPSConnection
            if url.scheme == "https"
            else http.client.HTTPConnection
        )
        with contextlib.closing(client(url.netloc, timeout=5)) as conn:
            conn.request(
                "GET", url.path.rstrip("/") + "/api/library/nzb/status", headers=headers
            )
            with conn.getresponse() as reply:
                if reply.status != 200:
                    return False
                body = reply.read(8193)
                if len(body) > 8192:
                    return False
                status = json.loads(body)
        catalog = status["catalog"]
        if not isinstance(catalog, dict):
            return False
        if (
            require_archive_key
            or os.environ.get("FLODNI_USENET_ARCHIVE_KEY_REQUIRED") == "1"
        ):
            locked = catalog.get("locked", 0)
            if (
                status.get("archive_key_ready") is not True
                or type(locked) is not int
                or locked != 0
                or status.get("reason")
            ):
                return False
        return (
            status["enabled"] is True
            and status["ready"] is True
            and status["degraded"] is False
            and type(status["connections"]) is int
            and status["connections"] == connections
            and type(catalog["limit_bytes"]) is int
            and catalog["limit_bytes"] == quota
            and type(catalog["releases"]) is int
            and catalog["releases"] >= 0
            and type(catalog["invalid"]) is int
            and catalog["invalid"] == 0
            and type(catalog["used_bytes"]) is int
            and 0 <= catalog["used_bytes"] < quota
        )
    except (OSError, http.client.HTTPException, ValueError, KeyError, TypeError):
        return False


def usenet_enabled():
    return os.environ.get("FLODNI_USENET_ENABLED") == "1"


def usenet_key():
    key = (KEY_DIR / "cloud-bridge-usenet-key").read_text().strip()
    if not re.fullmatch("[A-Fa-f0-9]{32}", key):
        raise ValueError("invalid Usenet key")
    return key


def bridge_port():
    port = int(PORT)
    if not 0 <= port <= 65535:
        raise ValueError
    return port


def check_running_usenet(*, require_archive_key=False):
    """Exercise the authenticated live SAB listener and its reader gate."""
    if not usenet_enabled():
        return False
    if require_archive_key and not usenet_ready(require_archive_key=True):
        return False
    try:
        query = urllib.parse.urlencode({"mode": "version", "apikey": usenet_key()})
        with contextlib.closing(
            http.client.HTTPConnection("127.0.0.1", bridge_port(), timeout=8)
        ) as conn:
            conn.request("GET", "/api?" + query)
            with conn.getresponse() as reply:
                if reply.status != 200:
                    return False
                body = reply.read(1025)
                if len(body) > 1024:
                    return False
                value = json.loads(body)
        return (
            isinstance(value, dict)
            and isinstance(value.get("version"), str)
            and bool(re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", value["version"]))
        )
    except (OSError, http.client.HTTPException, ValueError, RecursionError):
        return False


def _nzb_reply(reply, deadline, limit=NZB_REPLY_LIMIT):
    lengths = reply.headers.get_all("Content-Length", [])
    encodings = reply.headers.get_all("Transfer-Encoding", [])
    if encodings and (lengths or len(encodings) != 1 or not reply.chunked):
        raise ValueError("ambiguous NZB response framing")
    if lengths and (
        len(lengths) != 1
        or not re.fullmatch("[0-9]+", lengths[0])
        or int(lengths[0]) > limit
    ):
        raise ValueError("invalid NZB response length")
    try:
        raw = _bounded_body(reply, deadline, limit)
    except http.client.IncompleteRead:
        raise ValueError("incomplete NZB response") from None
    if lengths and int(lengths[0]) != len(raw):
        raise ValueError("incomplete NZB response")
    return json.loads(
        raw.decode("utf-8"),
        object_pairs_hook=unique_fields,
        parse_constant=finite_number,
        parse_float=finite_number,
    )


def submit_nzb(data):
    # A fixed endpoint, no redirects and no response text in errors or history.
    url = urllib.parse.urlsplit(FLODNI_URL)
    client = (
        http.client.HTTPSConnection
        if url.scheme == "https"
        else http.client.HTTPConnection
    )
    deadline = time.monotonic() + 330
    with contextlib.closing(client(url.netloc, timeout=330)) as conn:
        conn.request(
            "POST",
            url.path.rstrip("/") + "/api/library/nzb",
            data,
            {"Content-Type": "application/x-nzb", **flodni_auth()},
        )
        with conn.getresponse() as reply:
            if reply.status in NZB_REJECTIONS:
                fallback, reasons = NZB_REJECTIONS[reply.status]
                codes = reply.headers.get_all("X-Flodni-NZB-Reason", [])
                code = codes[0] if len(codes) == 1 else ""
                message = reasons.get(code)
                if message is None:
                    code, message = "unspecified", fallback
                details = reply.headers.get_all("X-Flodni-NZB-Detail", [])
                detail = details[0] if len(details) == 1 else ""
                explanation = NZB_DETAILS.get(code, {}).get(detail)
                log_detail = history_detail = ""
                if explanation:
                    message = explanation
                    log_detail = f" detail={detail}"
                    history_detail = f", {detail}"
                # A broken log stream must not turn a terminal rejection into a hold.
                with contextlib.suppress(OSError):
                    log(
                        f"Usenet NZB rejected status={reply.status} reason={code}{log_detail}"
                    )
                raise UnsupportedNZB(
                    f"{message} (Flodni HTTP {reply.status}, {code}{history_detail})",
                    missing=reply.status == 422 and code == "article_missing",
                )
            if reply.status != 201:
                raise TemporaryNZBError(reply)
            return _nzb_reply(reply, deadline)


def nzb_files(answer):
    release = answer["id"]
    files = answer["files"]
    if not re.fullmatch("[a-f0-9]{64}", release) or not 1 <= len(files) <= 64:
        raise ValueError
    paths = []
    size = 0
    for item in files:
        path, length = item["path"], item["size"]
        name = path.split("/")[-1]
        if (
            path != f"usenet/{release}/{name}"
            or name.startswith(".")
            or "\\" in name
            or not name.isprintable()
            or len(name.encode()) > 255
            or not name.lower().endswith((".mkv", ".mp4"))
            or path in paths
            or type(length) is not int
            or not 0 < length < 2**63  # Core mediaFile.Size is an int64.
        ):
            raise ValueError
        paths.append(path)
        size += length
    return paths, size


# This companion is independent of the legacy SAB journal. Keep only the
# local names, sizes and identifiers needed to compare this exact attempt.
MANIFEST_FILE = "usenet-manifests.json"
MANIFEST_BYTES = 16 * 1024 * 1024
MANIFEST_JOBS = 8192
MANIFEST_ERRORS = (
    OSError,
    ValueError,
    TypeError,
    KeyError,
    AttributeError,
    RecursionError,
)


def manifest_selection(answer):
    paths, size = nzb_files(answer)
    files = {
        path.rsplit("/", 1)[1]: row["size"]
        for path, row in zip(paths, answer["files"], strict=True)
    }
    return paths, size, {"id": answer["id"], "files": files}


def folded_name(name):
    # Order combining marks before folding can turn one into a base letter.
    decomposed = unicodedata.normalize("NFD", name)
    return unicodedata.normalize("NFC", decomposed.casefold())


def check_unambiguous(names):
    if len({folded_name(name) for name in names}) != len(names):
        raise ValueError


def attempt_fingerprint(job, selection):
    identity = [job[k] for k in ("nzo_id", "digest", "name", "category")]
    return hashlib.sha256(
        json.dumps([identity, selection], sort_keys=True).encode()
    ).hexdigest()


def manifest_stamp(info):
    if stat.S_IMODE(info.st_mode) != 0o600 or info.st_uid != os.geteuid():
        raise ValueError
    return stats_stamp(info)


def read_manifests(directory, jobs):
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    try:
        fd = os.open(MANIFEST_FILE, flags, dir_fd=directory)
    except FileNotFoundError:
        return {}, None
    with os.fdopen(fd, "rb") as stream:
        stamp = manifest_stamp(os.fstat(fd))
        raw = stream.read(MANIFEST_BYTES + 1)
        if len(raw) > MANIFEST_BYTES or manifest_stamp(os.fstat(fd)) != stamp:
            raise ValueError
    doc = json.loads(raw.decode(), object_pairs_hook=unique_fields)
    if (
        not isinstance(doc, dict)
        or set(doc) != {"version", "jobs"}
        or type(doc["version"]) is not int
        or doc["version"] != 1
        or not isinstance(doc["jobs"], dict)
        or len(doc["jobs"]) > MANIFEST_JOBS
    ):
        raise ValueError
    matched = {}
    for uid, record in doc["jobs"].items():
        if (
            not re.fullmatch("[a-f0-9]{32}", uid)
            or not isinstance(record, dict)
            or set(record) != {"attempt", "id", "files"}
            or not re.fullmatch("[a-f0-9]{64}", record["attempt"])
            or not re.fullmatch("[a-f0-9]{64}", record["id"])
            or not isinstance(record["files"], dict)
            or not 1 <= len(record["files"]) <= 64
        ):
            raise ValueError
        release = record["id"]
        _, size, selection = manifest_selection(
            {
                "id": release,
                "files": [
                    {"path": f"usenet/{release}/{name}", "size": length}
                    for name, length in record["files"].items()
                ],
            }
        )
        # Bound each basename before Unicode normalization.
        check_unambiguous(record["files"])
        job = jobs.get(uid)
        if job is None:  # Removal committed before its companion cleanup.
            continue
        if record["attempt"] != attempt_fingerprint(job, selection):
            raise ValueError
        if job["status"] == "Completed" and size != job["bytes"]:
            raise ValueError
        matched[uid] = record
    return matched, stamp


def update_manifests(jobs, job, selection=None):
    """Called under the SAB writer lock. Never replace an unverified snapshot."""
    with open_directory(STATE_DIR) as directory:
        uid = job["nzo_id"]
        # On removal the journal already committed without this row. Verify
        # its immutable fields before retiring or using its link evidence.
        records, stamp = read_manifests(
            directory, jobs if selection else jobs | {uid: job}
        )
        previous = records.pop(uid, None)
        if selection is not None:
            check_unambiguous(selection["files"])
            if len(records) >= MANIFEST_JOBS or previous is not None:
                raise ValueError
            records[uid] = {**selection, "attempt": attempt_fingerprint(job, selection)}
        elif previous is None:
            return None

        def unchanged():
            current = None
            with contextlib.suppress(FileNotFoundError):
                current = manifest_stamp(
                    os.stat(MANIFEST_FILE, dir_fd=directory, follow_symlinks=False)
                )
            if current != stamp or not os.path.samestat(
                os.fstat(directory), os.stat(STATE_DIR, follow_symlinks=False)
            ):
                raise ValueError
            return True

        save_journal(
            STATE_DIR / MANIFEST_FILE,
            {"version": 1, "jobs": records},
            guard=unchanged,
            limit=MANIFEST_BYTES,
        )
        return previous


def manifest_paths(record):
    return [f"usenet/{record['id']}/{name}" for name in record["files"]]


def interrupted_folder(parent, job, budget):
    folder = job_folder(job).name
    key = folded_name(folder)
    found = False
    for name in audit_entries(parent, budget):
        if budget["entries"] > OBSERVE_ENTRIES:
            raise OverflowError
        if folded_name(name) == key:
            if name != folder or found:
                raise ValueError
            found = True
    return folder if found else None


def remove_interrupted_links(job, record):
    """Only retire exact saved names and link text after a durable removal."""
    targets = link_targets(manifest_paths(record))
    with (
        audit_root(LINK_ROOT, verify=True) as root,
        audit_directory(
            job["category"], parent=root, verify=True, check_times=False
        ) as parent,
    ):
        folder = interrupted_folder(parent, job, Counter())
        if folder is None:
            return
        with open_directory(folder, parent=parent) as fd:
            # Do not let a case-folding volume turn a different leaf into a match.
            with os.scandir(fd) as entries:
                names = [entry.name for entry in islice(entries, OBSERVE_ENTRIES + 1)]
            if len(names) > OBSERVE_ENTRIES:
                raise OSError
            check_unambiguous(names)
            for name in names:
                if name not in targets:
                    continue
                entry = os.stat(name, dir_fd=fd, follow_symlinks=False)
                if (
                    stat.S_ISLNK(entry.st_mode)
                    and audit_target(fd, name, entry) == targets[name]
                ):
                    os.unlink(name, dir_fd=fd)
        remove_empty_directory(folder, parent)


def release_title(filename):
    title = re.sub(r"(?i)\.nzb$", "", filename)
    title = re.sub(r"[^\w .()+\[\]-]", "_", title).strip(" .")
    return title.encode()[:160].decode(errors="ignore").rstrip(" .") or "release"


def job_folder(job):
    prefix = job["nzo_id"][:USENET_FOLDER_PREFIX]
    return LINK_ROOT / job["category"] / f"{job['name']}.{prefix}"


def job_folder_key(job):
    # Preserve the physical spelling but reject aliases on staging volumes
    # that ignore case or canonical Unicode differences.
    return job["category"], folded_name(job_folder(job).name)


def clear_job_links(fd):
    for entry in os.listdir(fd):
        try:
            target = os.readlink(entry, dir_fd=fd)
        except OSError:
            continue
        if target.startswith(f"{CLOUD_ROOT}/usenet/"):
            os.unlink(entry, dir_fd=fd)


def job_links(job, paths=None):
    """Create or clean one staging directory, never following a directory symlink."""
    folder = job_folder(job)
    if folder.parent != LINK_ROOT / job["category"]:
        raise ValueError("invalid Usenet staging folder")
    with staging_category(job["category"]) as parent:
        if not paths:
            with open_directory(folder.name, parent=parent) as fd:
                clear_job_links(fd)
            remove_empty_directory(folder.name, parent)
            return
        os.mkdir(folder.name, dir_fd=parent)
        try:
            with open_directory(folder.name, parent=parent) as fd:
                try:
                    for link, target in link_targets(paths).items():
                        os.symlink(target, link, dir_fd=fd)
                except (OSError, ValueError):
                    clear_job_links(fd)
                    raise
        except (OSError, ValueError):
            remove_empty_directory(folder.name, parent)
            raise


class UsenetStagingError(Exception):
    """The optional SAB categories cannot be prepared for recovery."""


class Usenet(JobJournal):
    """Only job metadata survives restart. Neither NZBs nor provider responses do."""

    @classmethod
    def from_env(cls, directory=None):
        if not usenet_enabled():
            return None
        try:
            key = usenet_key()
        except (OSError, ValueError):
            log("Usenet unavailable: check the private SAB key and restart the bridge")
            return None
        try:
            return cls(key, directory, guard=cls.prepare_staging)
        except UsenetStagingError:
            log("Usenet unavailable: check category folders and restart the bridge")
            return None
        except (OSError, ValueError, RecursionError):
            log(
                "Usenet unavailable: check the private job journal and restart the bridge"
            )
            return None

    @staticmethod
    def prepare_staging():
        # Called after validation and the bounded recovery write, before replace.
        try:
            LINK_ROOT.mkdir(parents=True, exist_ok=True)
            for category in USENET_CATEGORIES:
                with staging_category(category, create=True) as fd:
                    if not os.access(".", os.R_OK | os.W_OK | os.X_OK, dir_fd=fd):
                        raise OSError
        except OSError as error:
            raise UsenetStagingError from error
        return True

    def __init__(self, key, directory=None, *, guard=None):
        self.key = key
        self.lock = threading.Lock()
        # Flodni admits one probe at a time. Hold at most one more NZB in memory.
        self.probe = threading.Lock()
        self.slots = threading.BoundedSemaphore(USENET_JOB_LIMIT)
        # Removal can race a probe. Keep its ID until the worker has finished
        # publishing or discarding the result, even if its job is gone.
        self.worker_ids = set()
        self.activity = UsenetActivity(directory)
        self.uploads = threading.BoundedSemaphore(2)
        self.path = STATE_DIR / "usenet.json"
        self.manifests_paused = False
        self.jobs = self.load_jobs()
        self.outcomes = JournalOutcomes()
        # Both maps belong to live jobs and never enter the SAB journal.
        self.rejection_messages = {}
        self.admitted_at = {}

        # Validate the whole journal before writing it or touching staging links.
        interrupted = Counter()
        for job in self.jobs.values():
            if job["status"] == "Queued":
                interrupted[job["category"]] += 1
                job.update(status="Paused", fail_message=USENET_INTERRUPTED)
            if job["status"] == "Failed" and job["fail_message"] in (
                USENET_TEMPORARY,
                USENET_INTERRUPTED,
            ):
                # Restore the hold for jobs written by an older bridge.
                job.update(status="Paused")
        self.save(guard=guard)
        for category, n in interrupted.items():
            count(category, interrupted=n)
        for job in self.jobs.values():
            if job["status"] == "Paused" and job["fail_message"] != USENET_INTERRUPTED:
                self.clean_held_staging(job)

    def load_jobs(self):
        try:
            data = read_journal(self.path)
        except FileNotFoundError:
            return {}
        except ValueError as error:
            raise ValueError("invalid Usenet job journal") from error
        return self.parse_jobs(data)

    @staticmethod
    def parse_jobs(data):
        rows = json.loads(
            data.decode(),
            object_pairs_hook=unique_fields,
            parse_constant=finite_number,
            parse_float=finite_number,
        )
        return Usenet.validate_jobs(rows)

    @staticmethod
    def validate_jobs(rows):
        if not isinstance(rows, dict):
            raise ValueError("invalid Usenet job journal")  # noqa: TRY004
        folders = set()
        for uid, job in rows.items():
            if (
                not isinstance(job, dict)
                or set(job)
                != {
                    "category",
                    "nzo_id",
                    "digest",
                    "name",
                    "status",
                    "bytes",
                    "fail_message",
                }
                or job["category"] not in USENET_CATEGORIES
                or job["nzo_id"] != uid
                or not re.fullmatch("[a-f0-9]{32}", uid)
                or not isinstance(job["digest"], str)
                or not re.fullmatch("[a-f0-9]{64}", job["digest"])
                or not isinstance(job["name"], str)
                or not job["name"]
                or job["name"] != release_title(job["name"] + ".nzb")
                or job["status"] not in (*USENET_QUEUE_STATES, "Completed", "Failed")
                or type(job["bytes"]) is not int
                or job["bytes"] < 0
                or job["fail_message"]
                not in (
                    "",
                    USENET_TEMPORARY,
                    USENET_INTERRUPTED,
                    USENET_REJECTED,
                )
            ):
                raise ValueError("invalid Usenet job journal")
            folder = job_folder_key(job)
            if folder in folders:
                raise ValueError("conflicting Usenet staging folders")
            folders.add(folder)
        return rows

    def clean_held_staging(self, job):
        try:
            job_links(job)
        except FileNotFoundError:
            pass
        except OSError as error:
            self.activity.local_failure("staging_failure", error)
            # Leave the hold in place. Removing it requires successful cleanup.
            log("Usenet held job staging cleanup unavailable")

    def save(self, *, guard=None):
        # Every in-flight worker must still be able to finish or recover.
        queued = sum(job["status"] == "Queued" for job in self.jobs.values())
        limit = AUDIT_MAX_BYTES - queued * USENET_QUEUE_RESERVE
        try:
            self.publish("Usenet", self.jobs, guard=guard, limit=limit)
        except Exception as error:
            self.activity.local_failure("journal_failure", error)
            raise

    def release_slot(self):
        # Decrement first so a newly admitted worker cannot inflate the peak.
        self.activity.record(slots_active=-1)
        self.slots.release()

    def fresh_id(self, category, name):
        # Caller holds the journal lock through insertion. Even a queued or
        # failed job can later clean its folder, including after a restart.
        for _ in range(8):
            uid = uuid.uuid4().hex
            if uid in self.jobs or uid in self.worker_ids:
                continue
            candidate = {"category": category, "name": name, "nzo_id": uid}
            key = job_folder_key(candidate)
            prefix = uid[:USENET_FOLDER_PREFIX]
            if any(
                other.startswith(prefix) and job_folder_key(job) == key
                for other, job in self.jobs.items()
            ):
                continue
            # A removed job may have left links behind. A dangling symlink
            # also occupies the name. Never follow it or its parent.
            try:
                with staging_category(category) as parent:
                    os.stat(
                        job_folder(candidate).name, dir_fd=parent, follow_symlinks=False
                    )
            except FileNotFoundError:
                return uid
        raise OSError("no unique Usenet staging folder")

    def add(self, category, filename, data, received=...):
        if received is ...:
            received = import_clock()
        digest = hashlib.sha256(data).hexdigest()
        with submission(category, 1) as delta, self.outcomes.updating(self.lock):
            self.require_writable()
            retry = False
            for job in self.jobs.values():
                if job["category"] != category or job["digest"] != digest:
                    continue
                if job["status"] != "Failed":
                    delta.update(deduplicated_posts=1, deduplicated_items=1)
                    self.activity.record(deduplicated_posts=1)
                    return job["nzo_id"]
                retry = retry or job["nzo_id"] not in self.outcomes.pending
            if not self.slots.acquire(blocking=False):
                self.activity.record(
                    refusals=1, slots_busy=1, refused_retries=int(retry)
                )
                delta["saturated"] += 1
                return None
            queued_at = time.monotonic_ns()
            self.activity.record(slots_active=1)
            # Start before publishing. Until the journal commits, add owns
            # the slot and the worker cannot submit or release it.
            committed = False

            def file_if_committed(uid, data):
                with self.lock:
                    if not committed:
                        return
                self.file(uid, data, queued_at)

            uid = None
            started = False
            try:
                name = release_title(filename)
                uid = self.fresh_id(category, name)
                self.jobs[uid] = LiveJob(
                    {
                        "nzo_id": uid,
                        "category": category,
                        "digest": digest,
                        "name": name,
                        "status": "Queued",
                        "bytes": 0,
                        "fail_message": "",
                    }
                )
                threading.Thread(
                    target=file_if_committed, args=(uid, data), daemon=True
                ).start()
                started = True
                with self.admitting((uid,)):
                    self.save()
            except Exception:
                if uid is not None and not self.paused:
                    self.jobs.pop(uid, None)
                self.activity.record(
                    refusals=1, worker_failure=int(uid is not None and not started)
                )
                self.release_slot()
                raise
            self.jobs[uid].admission = received, import_clock()
            self.outcomes.unstaged[uid] = self.jobs[uid]
            self.worker_ids.add(uid)
            committed = True
            # Optional age evidence cannot turn a committed add into a refusal.
            with contextlib.suppress(OSError, OverflowError, ValueError):
                self.admitted_at[uid] = int(time.time())
            self.activity.record(retries=int(retry), new_jobs=int(not retry))
            delta.update(jobs=1, retries=int(retry))
            return uid

    def timed_probe(self, data, queued_at):
        """One completion per actual request, independent of later removal or staging."""
        start = time.monotonic_ns()
        cause = None
        try:
            return manifest_selection(submit_nzb(data))
        except UnsupportedNZB as error:
            cause = "article_missing" if error.missing else "admission_rejected"
            raise
        except TemporaryNZBError as error:
            cause = error.cause
            raise
        except (OSError, http.client.HTTPException):
            cause = "transport_failure"
            raise
        except (ValueError, KeyError, TypeError, AttributeError, RecursionError):
            cause = "core_malformed"
            raise
        except Exception:
            cause = "worker_failure"
            raise
        finally:
            elapsed = time.monotonic_ns() - start
            self.activity.record(
                wait_count=1,
                wait_ms=max(0, start - queued_at) // 1_000_000,
                probe_count=1,
                probe_ms=max(0, elapsed) // 1_000_000,
                **({cause: 1} if cause else {}),
            )

    def record_manifest(self, job, selection=None):
        # Recovery evidence is optional. Its failure must not stop admission
        # or change the strict journal's independent durability policy.
        if self.manifests_paused:
            return None
        try:
            return update_manifests(self.jobs, job, selection)
        except MANIFEST_ERRORS as error:
            self.activity.local_failure("journal_failure", error)
            self.manifests_paused = isinstance(error, JournalPublished)
            with contextlib.suppress(OSError):
                if self.manifests_paused:
                    log(
                        "Usenet manifest sync failed after replacement. Evidence writes paused until restart."
                    )
                else:
                    log("Usenet manifest evidence unavailable")
            return None

    def file(self, uid, data, queued_at=None):
        if queued_at is None:
            queued_at = time.monotonic_ns()
        rejection_message = ""
        try:
            try:
                with self.probe:
                    with self.lock:
                        if self.paused or uid not in self.jobs:
                            return
                    paths, size, selection = self.timed_probe(data, queued_at)
                with self.outcomes.updating(self.lock):
                    job = self.jobs.get(uid)
                    if self.paused or job is None:  # changed during the probe
                        return
                    self.record_manifest(job, selection)
                    # A failed save can temporarily restore Queued after links exist.
                    self.outcomes.unstaged.pop(uid, None)
                    try:
                        job_links(job, paths)
                    except Exception as error:
                        self.activity.local_failure("staging_failure", error)
                        raise
                    job.update(status="Completed", bytes=size)
                    try:
                        self.save()
                    except JournalPublished:
                        return
                    except OSError:
                        # Keep a staged job out of completed history if its
                        # state could not be saved.
                        job.update(status="Queued", bytes=0)
                        raise
                    if isinstance(job, LiveJob):
                        job.staged = import_clock()
                count(job["category"], staged=1)
                return
            except UnsupportedNZB as err:
                status, reason = "Failed", USENET_REJECTED
                rejection_message = str(err)
            except Exception:  # noqa: BLE001 - transmit only the fixed hold reason
                status, reason = "Paused", USENET_TEMPORARY
            stage = "held" if status == "Paused" else "rejected"
            with self.outcomes.updating(self.lock):
                if self.paused:
                    return
                if job := self.jobs.get(uid):
                    self.outcomes.unstaged.pop(uid, None)
                    job.update(status=status, bytes=0, fail_message=reason)
                    if status == "Paused":
                        self.clean_held_staging(job)
                        log("Usenet job held: temporary Flodni or staging failure")
                    try:
                        self.save()
                    except JournalPublished:
                        return
                    except OSError:
                        self.outcomes.pending[uid] = job, stage
                        raise
                    if rejection_message:
                        self.rejection_messages[uid] = rejection_message
            if job:
                count(job["category"], **{stage: 1})
        except OSError:
            log("Usenet job state could not be saved")
        finally:
            with self.lock:
                self.worker_ids.discard(uid)
                self.release_slot()

    def poll(self, mode, fields):
        category = fields.get("category")
        start, limit = int(fields.get("start", 0)), int(fields.get("limit", 0))
        if min(start, limit) < 0:
            raise ValueError
        count(
            category if category in USENET_CATEGORIES else "unknown-usenet",
            poll=True,
            **({"queue_polls": 1} if mode == "queue" else {"history_polls": 1}),
        )
        with self.lock:
            slots = []
            for uid, job in reversed(self.jobs.items()):
                if category and category != job["category"]:
                    continue
                if (mode == "queue") != (job["status"] in USENET_QUEUE_STATES):
                    continue
                if mode == "queue":
                    slots.append(
                        {
                            "nzo_id": uid,
                            "filename": job["name"],
                            "cat": job["category"],
                            "status": job["status"],
                            "mb": 0,
                            "mbleft": 0,
                            "timeleft": "0:00:00",
                        }
                    )
                else:
                    storage = (
                        str(job_folder(job)) if job["status"] == "Completed" else ""
                    )
                    slots.append(
                        {k: v for k, v in job.items() if k != "digest"}
                        | {
                            "storage": storage,
                            "fail_message": self.rejection_messages.get(
                                uid, job["fail_message"]
                            ),
                        }
                    )
            return {
                mode: {
                    "paused": False,
                    "slots": slots[start : start + limit if limit else None],
                }
            }

    def remove(self, fields):
        observer = Bridge.history
        cutoff = time.time() if observer else None
        uid = fields.get("value")
        with contextlib.ExitStack() as removed, self.outcomes.updating(self.lock):
            self.require_writable()
            job = self.jobs.get(uid)
            if not job or fields.get("category", job["category"]) != job["category"]:
                return
            clean_links = job["status"] == "Paused" or (
                fields.get("del_files") == "1" and job["status"] == "Completed"
            )
            receipt = self.receipt("Usenet", uid, job)
            del self.jobs[uid]
            try:
                # A failed journal write must leave the completed job readable.
                self.save()
            except JournalPublished:
                raise
            except OSError:
                self.jobs[uid] = job
                raise
            self.outcomes.removed(uid, job)
            if observer:
                removed.callback(observer.removed, job, observed_at=cutoff, **receipt)
            self.rejection_messages.pop(uid, None)
            self.admitted_at.pop(uid, None)
            record = self.record_manifest(job)
            if interruption(job):
                if record:
                    self.clean_removed_staging(job, record)
            elif clean_links:
                # After the durable removal, a cleanup error can leave staging
                # behind but cannot resurrect a Completed job with no file.
                self.clean_removed_staging(job)

    def clean_removed_staging(self, job, record=None):
        try:
            if record:
                remove_interrupted_links(job, record)
            else:
                job_links(job)
        except FileNotFoundError:
            pass
        except (OSError, ValueError, OverflowError, AuditInputChanged) as error:
            self.activity.local_failure("staging_failure", error)
            log("Usenet job removed; staging cleanup incomplete")


# --- the qBittorrent Web API ----------------------------------------------------------

QBIT_WRITE_ROUTES = {
    "/api/v2/auth/login",
    "/api/v2/torrents/add",
    "/api/v2/torrents/delete",
}

PREFERENCES = {
    "save_path": str(LINK_ROOT),
    # A ratio limit of 0 with "pause" lets Radarr and Sonarr remove a finished
    # download, which removes only its symlinks.
    "max_ratio_enabled": True,
    "max_ratio": 0,
    "max_ratio_act": 0,
    "max_seeding_time_enabled": False,
    "max_seeding_time": -1,
    "max_inactive_seeding_time_enabled": False,
    "max_inactive_seeding_time": -1,
    "queueing_enabled": False,
    # While a grab is being filed it reports metaDL, which Radarr shows as queued only
    # when DHT is on. Flodni's own DHT setting is separate.
    "dht": True,
}


def http_authority(value):
    """Parse an HTTP host with an optional port, excluding URL components."""
    if not re.fullmatch(r"(?:[a-zA-Z0-9._-]+|\[[0-9a-fA-F:.]+\])(?::[0-9]+)?", value):
        return None
    try:
        host = urllib.parse.urlsplit("//" + value)
        port = host.port
    except ValueError:
        return None
    return host.hostname, 80 if port is None else port


def torrent_info(t):
    folder = LINK_ROOT / t["category"]
    hidden = t["state"] in ("checkingDL", "stoppedDL")
    return {
        "hash": t["hash"],
        "name": t["name"],
        "size": t.get("size", 0),
        "total_size": t.get("size", 0),
        "progress": t.get("progress", 0),
        "eta": 0 if t.get("progress") == 1 else 8640000,
        "state": t["state"],
        "category": t["category"],
        "tags": "",
        "save_path": "" if hidden else str(folder),
        "content_path": ""
        if hidden
        else t.get("content_path") or str(folder / safe_name(t["name"])),
        "added_on": t.get("added_on", -1),
        "completion_on": t.get("completion_on", -1),
        "ratio": 0,
        "ratio_limit": -2,
        "seeding_time": 0,
        "seeding_time_limit": -2,
        "inactive_seeding_time_limit": -2,
        "last_activity": t.get("completion_on", t.get("added_on", -1)),
        "dlspeed": 0,
        "upspeed": 0,
        "num_seeds": 0,
        "num_leechs": 0,
        "message": t.get("message", ""),
    }


class Bridge(BaseHTTPRequestHandler):
    server_version = "flodni-bridge"
    store = None
    counts = None
    submissions = None
    history = None
    password = None
    sessions: ClassVar[set[str]] = set()
    usenet = None

    def log_message(self, fmt, *args):
        pass  # the bridge logs what it files, not every poll

    def reply(self, body, status=200, content_type="text/plain", headers=()):
        raw = (
            body
            if isinstance(body, bytes)
            else (
                json.dumps(body).encode()
                if not isinstance(body, str)
                else body.encode()
            )
        )
        if not isinstance(body, (str, bytes)):
            content_type = "application/json"
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(raw)))
        for k, v in headers:
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(raw)

    def form(self):
        length = int(self.headers.get("Content-Length") or 0)
        if not 0 <= length <= 16 * 1024 * 1024:
            raise ValueError("invalid request size")
        body = self.rfile.read(length) if length else b""
        if len(body) != length:
            raise ValueError("incomplete request")
        return parse_form(self.headers.get("Content-Type", ""), body)

    def authorized(self):
        cookie = self.headers.get("Cookie", "")
        sid = dict(p.strip().split("=", 1) for p in cookie.split(";") if "=" in p).get(
            "SID"
        )
        return sid in self.sessions

    def same_origin_write(self):
        fetch_sites = self.headers.get_all("Sec-Fetch-Site", [])
        if fetch_sites and fetch_sites not in (["same-origin"], ["none"]):
            return False
        origins = self.headers.get_all("Origin", [])
        if not origins:
            return True  # Native download clients do not send Origin.
        hosts = self.headers.get_all("Host", [])
        if (
            len(origins) != 1
            or len(hosts) != 1
            or not origins[0].lower().startswith("http://")
        ):
            return False
        origin = http_authority(origins[0][len("http://") :])
        return origin is not None and origin == http_authority(hosts[0])

    def do_GET(self):
        self.route("GET")

    def do_POST(self):
        # Headers have arrived. Include body transfer, validation and admission.
        self.received = import_clock()
        self.route("POST")

    def route(self, method):
        path = ""
        try:
            url = urllib.parse.urlsplit(self.path)
            query = {k: v[0] for k, v in urllib.parse.parse_qs(url.query).items()}
            path = url.path.rstrip("/")
            if path == "/api":
                return self.sab(method, query)
            if path == "/health":
                return self.reply("ok")
            if path in QBIT_WRITE_ROUTES:
                if method != "POST":
                    return self.reply(
                        "method not allowed", 405, headers=[("Allow", "POST")]
                    )
                if not self.same_origin_write():
                    return self.reply("Forbidden", 403)
            fields, files = self.form() if method == "POST" else ({}, [])
            if path == "/api/v2/auth/login":
                if secrets.compare_digest(
                    fields.get("password", "").encode(), self.password.encode()
                ):
                    sid = secrets.token_hex(16)
                    self.sessions.add(sid)
                    return self.reply(
                        "Ok.",
                        headers=[
                            (
                                "Set-Cookie",
                                f"SID={sid}; HttpOnly; path=/; SameSite=Strict",
                            )
                        ],
                    )
                return self.reply("Fails.")
            if not path.startswith("/api/v2/"):
                return self.reply("not found", 404)
            if not self.authorized():
                return self.reply("Forbidden", 403)
            return self.api(path[len("/api/v2/") :], {**query, **fields}, files)
        except JournalPaused:
            message = "journal writes paused until restart"
            if path == "/api":
                return self.reply({"status": False, "error": message}, 500)
            return self.reply(message, 500)
        except Exception:  # noqa: BLE001 - request failures can contain private text
            log("Bridge request failed")
            if path == "/api":
                return self.reply({"status": False, "error": "bridge failure"}, 500)
            return self.reply("bridge failure", 500)

    def sab(self, method, fields):
        backend = self.usenet
        if not backend:
            if usenet_enabled():
                return self.reply({"status": False, "error": "Usenet unavailable"}, 503)
            return self.reply("not found", 404)
        if not secrets.compare_digest(
            fields.get("apikey", "").encode(), backend.key.encode()
        ):
            return self.reply("Forbidden", 403)
        mode = fields.get("mode")
        admission = (
            mode == "addfile"
            and method == "POST"
            and fields.get("cat") in USENET_CATEGORIES
        )
        if (
            mode in ("version", "get_config", "fullstatus") or admission
        ) and not usenet_ready():
            if admission:
                backend.activity.record(refusals=1, admission_unavailable=1)
            return self.reply({"status": False, "error": "Usenet unavailable"}, 503)
        if mode == "version":
            return self.reply({"version": "4.3.0"})
        if mode == "get_config":
            return self.reply(
                {
                    "config": {
                        "misc": {
                            "complete_dir": str(LINK_ROOT),
                            "history_retention_option": "all",
                        },
                        "categories": [
                            {"name": c, "dir": c} for c in USENET_CATEGORIES
                        ],
                        "sorters": [],
                    }
                }
            )
        if mode == "fullstatus":
            return self.reply({"status": {"completedir": str(LINK_ROOT)}})
        try:
            if mode in ("queue", "history"):
                if fields.get("name") == "delete":
                    backend.remove(fields)
                    return self.reply({"status": True})
                return self.reply(backend.poll(mode, fields))
            category = fields.get("cat")
            if admission:
                try:
                    length = int(self.headers.get("Content-Length", 0))
                except ValueError:
                    backend.activity.record(refusals=1, invalid_upload=1)
                    raise
                if not 0 < length <= NZB_LIMIT + 65536:
                    backend.activity.record(refusals=1, invalid_upload=1)
                    if length > NZB_LIMIT + 65536:
                        count(category, oversized_uploads=1)
                    return self.reply("invalid size", 413)
                if not backend.uploads.acquire(blocking=False):
                    backend.activity.record(refusals=1, upload_busy=1)
                    count(category, busy_uploads=1)
                    return self.reply("busy", 503)
                try:
                    self.connection.settimeout(30)
                    body = self.rfile.read(length)
                    if len(body) != length:
                        raise ValueError
                    _, files = parse_form(
                        self.headers.get("Content-Type", ""), body, filenames=True
                    )
                    ((name, data, filename),) = files
                    if name != "name" or not 0 < len(data) <= NZB_LIMIT:
                        if len(data) > NZB_LIMIT:
                            count(category, oversized_uploads=1)
                        raise ValueError
                except ValueError:
                    backend.activity.record(refusals=1, invalid_upload=1)
                    raise
                except (OSError, http.client.HTTPException):
                    backend.activity.record(refusals=1, transport_failure=1)
                    raise
                else:
                    uid = backend.add(
                        category, filename, data, getattr(self, "received", None)
                    )
                finally:
                    backend.uploads.release()
                if not uid:
                    return self.reply("busy", 503)
                return self.reply({"status": True, "nzo_ids": [uid]})
        except ValueError:
            pass
        return self.reply({"status": False, "error": "invalid request"}, 400)

    def api(self, name, fields, files):
        store = self.store
        if name == "app/version":
            return self.reply(APP_VERSION)
        if name == "app/webapiVersion":
            return self.reply(WEBAPI_VERSION)
        if name == "app/preferences":
            return self.reply(PREFERENCES)
        if name == "torrents/categories":
            return self.reply(
                {c: {"name": c, "savePath": str(LINK_ROOT / c)} for c in CATEGORIES}
            )
        if name == "torrents/info":
            category = fields.get("category")
            count(
                category if category in CATEGORIES else "unknown-cloud",
                poll=True,
                info_polls=1,
            )
            torrents = store.all()
            if fields.get("category"):
                torrents = [t for t in torrents if t["category"] == fields["category"]]
            if fields.get("hashes"):
                wanted = set(fields["hashes"].lower().split("|"))
                torrents = [t for t in torrents if t["hash"] in wanted]
            return self.reply([torrent_info(t) for t in torrents])
        if name in ("torrents/properties", "torrents/files"):
            t = store.get(fields.get("hash", "").lower())
            count(
                t["category"] if t else "unknown-cloud",
                poll=True,
                **(
                    {"files_polls": 1}
                    if name == "torrents/files"
                    else {"properties_polls": 1}
                ),
            )
            if not t:
                return self.reply("Not Found", 404)
            if name == "torrents/files":
                return self.reply(
                    [
                        {
                            "index": i,
                            "name": f["name"],
                            "size": f["size"],
                            "progress": 1,
                            "priority": 1,
                        }
                        for i, f in enumerate(t.get("files", []))
                    ]
                )
            info = torrent_info(t)
            return self.reply(
                {
                    "save_path": info["save_path"],
                    "total_size": info["size"],
                    "seeding_time": 0,
                }
            )
        if name == "torrents/add":
            return self.add(fields, files)
        if name == "torrents/delete":
            hashes = fields.get("hashes", "").lower()
            with store.lock:
                store.require_writable()
                targets = list(store.torrents) if hashes == "all" else hashes.split("|")
            for h in filter(None, targets):
                store.remove(h, delete_files=fields.get("deleteFiles") == "true")
            return self.reply("")
        if name in (
            "torrents/createCategory",
            "torrents/setCategory",
            "torrents/setShareLimits",
            "torrents/topPrio",
            "torrents/bottomPrio",
            "torrents/setForceStart",
            "torrents/start",
            "torrents/stop",
            "torrents/resume",
            "torrents/pause",
        ):
            return self.reply("")  # nothing to schedule: the bridge never downloads
        return self.reply("Not Found", 404)

    def add(self, fields, files):
        category = fields.get("category", "")
        if category not in CATEGORIES:
            log("Torrent refused: unknown category")
            return self.reply("Fails.")
        grabs = []
        try:
            for _, data in files:
                info_hash, name, _ = torrent_identity(data)
                grabs.append(
                    (info_hash, name if name.strip() else info_hash, data, None)
                )
            for url in filter(None, fields.get("urls", "").splitlines()):
                # Radarr and Sonarr fetch .torrent links themselves.
                info_hash, name, url = normalize_magnet(url)
                grabs.append(
                    (info_hash, name if name.strip() else info_hash, None, url)
                )
            if any(not torrent_text(name) for _, name, _, _ in grabs):
                raise ValueError("invalid torrent name")
        except ValueError:
            log("Torrent refused: invalid torrent or magnet")
            return self.reply("Fails.")
        if not grabs:
            return self.reply("Fails.")
        try:
            admitted = self.store.claim(
                grabs, category, getattr(self, "received", None)
            )
        except TorrentBatchTooLarge:
            hint = f"Split into batches of at most {FILING_CAPACITY} new torrents"
            log(f"Torrent batch refused: {hint}")
            return self.reply("Fails.", headers=[("X-Flodni-Torrent-Hint", hint)])
        if not admitted:
            return self.reply("busy", 503, headers=[("Retry-After", "5")])
        return self.reply("Ok.")


# --- optional read-only Dashboard API -------------------------------------------------

DASHBOARD_LIMIT = 200
DASHBOARD_DETAILS = {
    f"{message} (Flodni HTTP {status}, {code})": code
    for status, (_, reasons) in NZB_REJECTIONS.items()
    for code, message in reasons.items()
}
DASHBOARD_DETAILS.update(
    {
        f"{message} (Flodni HTTP {status}, {code}, {detail})": f"{code}.{detail}"
        for status, (_, reasons) in NZB_REJECTIONS.items()
        for code in reasons
        for detail, message in NZB_DETAILS.get(code, {}).items()
    }
)


def dashboard_title(job, credentials):
    """Treat release names as untrusted, even after SAB filename cleanup."""
    name = job.get("name")
    hidden = "Hidden title"
    if not isinstance(name, str) or not 1 <= len(name) <= 160:
        return hidden
    if not re.fullmatch(r"[\w .()+\[\]'-]+", name) or "_" in name:
        return hidden
    # The torrent stub and SAB folder use 8 and 12 hex characters. Compare
    # overlapping fragments so multi-episode tags can still contain long hex runs.
    identifiers = " ".join(
        job.get(key, "")[:64] for key in ("hash", "nzo_id", "digest")
    ).lower()
    fragments = re.findall(r"(?=([0-9a-f]{8}))", name.lower())
    title = " ".join(name.replace(".", " ").split())
    if (
        not title
        or len(title.encode()) > 160
        or re.search(r"(?i)[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", name)
        or any(fragment in identifiers for fragment in fragments)
        or re.search(r"[a-zA-Z0-9]{24}|[0-9a-fA-F]{16}|\d{9}", name)
        or re.search(r"\d{1,3}(?:\.\d{1,3}){3}", name)
        or re.search(
            r"(?i)\b(?:https?|udp|magnet|tracker|announce|password|token|apikey|bearer)\b",
            name,
        )
        or any(secret in name or secret in title for secret in credentials)
    ):
        return hidden
    return title


def dashboard_group(job, torrent, cached):
    """Fixed labels for a whole journal. Read each cached outcome only once."""
    category = job.get("category")
    if torrent:
        app = CATEGORIES.get(category, "unknown")
        stage = {
            "metaDL": "in_progress",
            "checkingDL": "in_progress",
            "stoppedDL": "on_hold",
            "stoppedUP": "staged",
            "error": "failed",
        }.get(job.get("state"), "unknown")
    else:
        app = {"sonarr-usenet": "sonarr", "radarr-usenet": "radarr"}.get(
            category, "unknown"
        )
        stage = {
            "Queued": "in_progress",
            "Paused": "on_hold",
            "Completed": "staged",
            "Failed": "failed",
        }.get(job.get("status"), "unknown")
    outcome = "unknown"
    if (
        stage == "staged"
        and cached
        and app != "unknown"
        and cached["outcome"] in CLIENT_OUTCOMES
    ):
        outcome = cached["outcome"]
    reason = "none"
    if stage == "on_hold":
        reason = (
            "readiness"
            if torrent
            else {
                USENET_TEMPORARY: "temporary",
                USENET_INTERRUPTED: "interrupted",
            }.get(job.get("fail_message"), "unknown")
        )
    return app, "torrent" if torrent else "usenet", stage, reason, outcome


def dashboard_job(
    job,
    group,
    rejection,
    credentials,
    *,
    sampled_at=None,
    admitted_at=None,
    cached=None,
):
    app, protocol, stage, reason, outcome = group
    if app == "unknown":
        raise ValueError("invalid dashboard job category")
    detail = ""
    if (
        stage == "failed"
        and protocol == "usenet"
        and job.get("fail_message") == USENET_REJECTED
    ):
        reason = "rejected"
        detail = DASHBOARD_DETAILS.get(rejection, "")
    elif stage in ("unknown", "failed"):
        reason = "unknown"
    row = {
        "app": app,
        "protocol": protocol,
        "title": dashboard_title(job, credentials),
        "stage": stage,
        "outcome": outcome,
        "reason": reason,
        "detail": detail,
    }
    added = job.get("added_on") if protocol == "torrent" else admitted_at
    if sampled_at is not None and type(added) is int and 0 < added <= sampled_at:
        row["age_seconds"] = sampled_at - added
    evidence = cached.get("import_evidence") if cached else None
    if (
        stage == "staged"
        and isinstance(evidence, dict)
        and cached["outcome"] == outcome
        and evidence.keys() == {"targets", "imported", "failed", "ignored"}
        and all(type(n) is int and n >= 0 for n in evidence.values())
        and sum(evidence.values()) <= HISTORY_PAGE_SIZE
    ):
        row["import_evidence"] = evidence.copy()
        waiting = cached.get("queue_reason")
        if (
            outcome == "unknown"
            and evidence["targets"] > 0
            and not evidence["failed"]
            and not evidence["imported"]
            and waiting in QUEUE_REASONS.values()
        ):
            row["queue_reason"] = waiting
    # Earlier Dashboard versions reject the entire snapshot if a torrent
    # row uses the Usenet-only on_hold stage.
    if reason == "readiness":
        row.update(stage="unknown", reason="unknown", readiness_hold=True)
    return row


DASHBOARD_EVENTS = SUBMISSIONS | CLIENT_EVENTS | {"failed", "held", "rejected"}
DASHBOARD_SOURCES = {
    "sonarr-cloud": ("sonarr", "torrent"),
    "radarr-cloud": ("radarr", "torrent"),
    "sonarr-usenet": ("sonarr", "usenet"),
    "radarr-usenet": ("radarr", "usenet"),
}


def dashboard_history(counts):
    """Copy only recorded events, without taking a job lock or flushing counters."""
    if not counts.lock.acquire(timeout=0.1):
        return {"status": "busy", "today": stats_day().isoformat(), "rows": []}
    try:
        today = stats_day()
        degraded = {"status": "degraded", "today": today.isoformat(), "rows": []}
        if (
            counts.degraded
            or not isinstance(counts.days, dict)
            or len(counts.days) > 30
        ):
            return degraded
        try:
            days = retained_days(counts.days, today)
        except (TypeError, ValueError):
            return degraded
        rows = []
        for day in sorted(days, reverse=True):
            groups = days[day]
            if not isinstance(groups, dict) or not groups:
                return degraded
            for category, totals in groups.items():
                if not valid_counts(category, totals):
                    return degraded
                selected = {k: n for k, n in totals.items() if k in DASHBOARD_EVENTS}
                if not selected:
                    continue
                # JSON integers must survive a browser's Number conversion.
                if category not in DASHBOARD_SOURCES or any(
                    n > (1 << 53) - 1 for n in selected.values()
                ):
                    return degraded
                app, protocol = DASHBOARD_SOURCES[category]
                rows.append(
                    {
                        "day": day,
                        "app": app,
                        "protocol": protocol,
                        "counts": selected,
                    }
                )
        return {"status": "ok", "today": today.isoformat(), "rows": rows}
    finally:
        counts.lock.release()


def dashboard_snapshot(server, history, *, batch=None):
    """Count each journal once. Full screening runs outside the job locks."""
    removals = {}
    groups = Counter()
    sampled_at = int(time.time())
    optional = {}
    torrents, news = [], []
    for source, rows in ((server.store, torrents), (server.usenet, news)):
        if source is None:
            continue
        captured = []
        if not source.lock.acquire(timeout=0.25):
            return None
        try:
            torrent = source is server.store
            if (
                torrent
                and source.readiness is not None
                and (activity := source.readiness.snapshot_locked())
            ):
                optional["mounted_activity"] = activity
                optional["mounted_details"] = source.readiness.details.copy()
            jobs = source.torrents if torrent else source.jobs
            if batch is not None:
                if batch.total + len(jobs) > IMPORT_BATCH_JOBS:
                    return None
                deadline = time.monotonic() + 0.25
            key = "torrent_before_staging" if torrent else "usenet_before_staging"
            removals[key] = source.outcomes.removed_before_staging
            for uid, job in reversed(jobs.items()):
                cached = None
                if history is not None and _history_eligible(job):
                    cached = history.observation(job, evict=False)
                group = dashboard_group(job, torrent, cached)
                groups[group] += 1
                if batch is not None or len(captured) < DASHBOARD_LIMIT:
                    rejection = ""
                    admitted_at = None
                    if not torrent:
                        rejection = source.rejection_messages.get(uid, "")
                        admitted_at = source.admitted_at.get(uid)
                    if batch is not None and time.monotonic() >= deadline:
                        return None
                    timing = (
                        job.timing_ms(group[2], cached)
                        if isinstance(job, LiveJob)
                        else None
                    )
                    attempt = getattr(job, "attempt", None)
                    captured.append(
                        (
                            job.copy(),
                            group,
                            rejection,
                            admitted_at,
                            cached,
                            timing,
                            attempt,
                        )
                    )
        finally:
            source.lock.release()
        for job, group, rejection, admitted_at, cached, timing, attempt in captured:
            row = dashboard_job(
                job,
                group,
                rejection,
                server.credentials,
                sampled_at=sampled_at,
                admitted_at=admitted_at,
                cached=cached,
            )
            if timing:
                row["timing_ms"] = timing
            if (
                attempt
                and group[2] != "unknown"
                and row["title"] != "Hidden title"
                and not any(secret in attempt for secret in server.credentials)
            ):
                row["attempt"] = attempt
            if batch is None:
                rows.append(row)
            else:
                batch.append(row)
        captured.clear()
    total = groups.total()
    usenet = (
        "enabled"
        if server.usenet is not None
        else ("unavailable" if usenet_enabled() else "disabled")
    )
    take = min(len(torrents), DASHBOARD_LIMIT - min(len(news), DASHBOARD_LIMIT // 2))
    snapshot = {
        "version": server.bridge_version,
        "jobs": torrents[:take] + news[: DASHBOARD_LIMIT - take],
        "total_jobs": total,
        "removals": removals,
        "truncated": total > DASHBOARD_LIMIT,
        **optional,
        "status": {
            "sampled_at": sampled_at,
            "usenet": usenet,
            "history_checks": history is not None,
            "groups": [
                {
                    "app": app,
                    "protocol": protocol,
                    "stage": stage,
                    "reason": reason,
                    "outcome": outcome,
                    "count": n,
                }
                for (app, protocol, stage, reason, outcome), n in sorted(groups.items())
            ],
        },
    }
    if server.usenet is not None:
        activity = server.usenet.activity.snapshot()
        if activity is not None:
            snapshot["usenet_activity"] = activity
        admission = server.usenet.activity.admission_snapshot()
        if admission is not None:
            snapshot["usenet_admission"] = admission
    return snapshot


IMPORT_BATCH_JOBS = 200_000
IMPORT_BATCH_BYTES = 64 << 20
IMPORT_BATCH_IDLE = 60


class ImportBatch:
    """One explicit, frozen read. Retain only unsent, screened page bytes."""

    def __init__(self, server):
        self.key = secrets.token_hex(16)
        self.token = server.dashboard_token
        self.credentials = frozenset(server.credentials)
        self.deadline = time.monotonic() + 4
        self.total = self.size = self.page = 0
        self.pages = deque()
        self.pending = []

    def append(self, row):
        self.pending.append(row)
        self.total += 1
        if len(self.pending) == DASHBOARD_LIMIT:
            self.flush()

    def flush(self):
        if time.monotonic() >= self.deadline:
            raise ValueError("import snapshot unavailable")
        raw = json.dumps(
            self.pending, separators=(",", ":"), ensure_ascii=False
        ).encode()
        self.size += len(raw)
        if self.size > IMPORT_BATCH_BYTES or len(raw) > 256 << 10:
            raise ValueError("import snapshot too large")
        self.pages.append(raw)
        self.pending.clear()

    def current(self, server):
        return (
            time.monotonic() < self.deadline
            and self.token == server.dashboard_token
            and self.credentials == server.credentials
        )

    def read(self, server, snapshot):
        if not self.current(server):
            raise ValueError("import snapshot unavailable")
        if self.pending or not self.pages:
            self.flush()
        result = {
            **snapshot,
            "schema": 1,
            "batch": self.key,
            "page": self.page,
            "version": server.bridge_version,
            "total_jobs": self.total,
            "jobs": json.loads(self.pages.popleft()),
        }
        text = json.dumps(result, separators=(",", ":"), ensure_ascii=False)
        if len(text.encode()) > 256 << 10:
            raise ValueError("import page too large")
        self.page += 1
        self.deadline = time.monotonic() + IMPORT_BATCH_IDLE
        server.import_batch = self if self.pages else None
        return text


class StatusHandler(BaseHTTPRequestHandler):
    timeout = 5

    def log_message(self, fmt, *args):
        pass  # The request line and headers are private.

    def reply(self, status, text):
        data = text.encode()
        self.send_response_only(status)
        if status == 401:
            self.send_header("WWW-Authenticate", "Bearer")
        if status == 405:
            self.send_header("Allow", "GET")
        if status == 200:
            paused = [
                kind
                for kind, source in (
                    ("torrent", self.server.store),
                    ("usenet", self.server.usenet),
                )
                if source is not None and source.paused
            ]
            if paused:
                self.send_header("X-Flodni-Paused-Journals", ", ".join(paused))
        kind = "application/json" if status == 200 else "text/plain"
        self.send_header("Content-Type", kind + "; charset=utf-8")
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("Referrer-Policy", "no-referrer")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header(
            "Content-Security-Policy",
            "default-src 'none'; frame-ancestors 'none'; "
            "base-uri 'none'; form-action 'none'",
        )
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def send_error(self, code, message=None, explain=None):
        # BaseHTTPRequestHandler includes request text in its default errors.
        if code == 501:
            return self.reply(405, "Method not allowed")
        return self.reply(400, "Bad request")

    def do_GET(self):
        # The base handler normalizes leading double slashes in self.path.
        target = self.requestline.split()[1]
        if target not in ("/api/dashboard/v1", "/api/dashboard/v1/imports"):
            return self.reply(404, "Not found")
        headers = self.headers.get_all("Authorization", [])
        scheme, _, token = (
            headers[0].partition(" ") if len(headers) == 1 else ("", "", "")
        )
        if scheme.lower() != "bearer" or not secrets.compare_digest(
            token.encode(), self.server.dashboard_token
        ):
            return self.reply(401, "Authentication required")
        if "Origin" in self.headers or "Sec-Fetch-Site" in self.headers:
            return self.reply(403, "Forbidden")
        try:
            if target == "/api/dashboard/v1/imports":
                return self.import_page()
            snapshot = dashboard_snapshot(self.server, Bridge.history)
            if snapshot is None:
                return self.reply(503, "Status unavailable")
            counts = Bridge.counts
            if counts is not None:
                snapshot["history"] = dashboard_history(counts)
            if Bridge.submissions is not None and (
                submissions := Bridge.submissions.snapshot()
            ):
                snapshot["submissions"] = submissions
            text = json.dumps(snapshot, separators=(",", ":"), ensure_ascii=False)
        except (KeyError, TypeError, ValueError):
            return self.reply(503, "Status unavailable")
        return self.reply(200, text)

    def import_page(self):
        pages = self.headers.get_all("X-Flodni-Page", [])
        keys = self.headers.get_all("X-Flodni-Batch", [])
        if len(pages) != 1 or not re.fullmatch(r"0|[1-9][0-9]{0,2}", pages[0]):
            return self.reply(400, "Invalid page")
        page = int(pages[0])
        server = self.server
        if page == 0:
            if keys:
                return self.reply(400, "Invalid page")
            server.import_batch = None
            batch = ImportBatch(server)
            snapshot = dashboard_snapshot(server, Bridge.history, batch=batch)
            if snapshot is None:
                return self.reply(503, "Status unavailable")
            del snapshot["truncated"]
        else:
            if len(keys) != 1 or not re.fullmatch("[0-9a-f]{32}", keys[0]):
                return self.reply(400, "Invalid page")
            server.service_actions()
            batch = server.import_batch
            if batch is None or batch.page != page or keys[0] != batch.key:
                return self.reply(409, "Snapshot expired")
            server.import_batch = None
            snapshot = {}
        return self.reply(200, batch.read(server, snapshot))


class StatusServer(socketserver.TCPServer):
    # One independent reader with a socket timeout. No per-request threads.
    allow_reuse_address = True
    import_batch = None

    def service_actions(self):
        # serve_forever also calls this while idle. The same thread owns
        # requests and housekeeping, with no background worker or timer.
        batch = self.import_batch
        if batch and not batch.current(self):
            self.import_batch = None

    def handle_error(self, request, client_address):
        log("Bridge status connection failed")


def status_address():
    port = os.environ["BRIDGE_UI_PORT"]
    if (
        not re.fullmatch("[1-9][0-9]{0,4}", port)
        or int(port) > 65535
        or int(port) == bridge_port()
    ):
        raise ValueError("invalid status port")
    host = ipaddress.IPv4Address(os.environ.get("BRIDGE_UI_BIND", "127.0.0.1"))
    if not (
        host.is_loopback
        or host.is_unspecified
        or any(
            host in ipaddress.IPv4Network(network)
            for network in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
        )
    ):
        raise ValueError("invalid status bind address")
    return str(host), int(port)


def dashboard_config(api_password, usenet):
    token = (KEY_DIR / "bridge-dashboard-token").read_bytes().removesuffix(b"\n")
    if not re.fullmatch(rb"[!-~]{32,4096}", token):
        raise ValueError("invalid dashboard token")
    credentials = {api_password}
    if usenet is not None:
        credentials.add(usenet.key)
    for path in (
        KEY_DIR / "cloud-bridge-usenet-key",
        KEY_DIR / "sonarr-key",
        KEY_DIR / "radarr-key",
        FLODNI_TOKEN_FILE,
    ):
        with contextlib.suppress(FileNotFoundError):
            credentials.add(path.read_text().strip())
    if token.decode() in credentials:
        raise ValueError("dashboard token reused")
    credentials.discard("")
    credentials.add(token.decode())
    version = Path(__file__).with_name("VERSION").read_text().strip()
    if not re.fullmatch(r"[0-9]{4}\.[0-9]{1,2}\.[0-9]{1,10}", version):
        raise ValueError("invalid bridge version")
    return token, credentials, version


@contextlib.contextmanager
def status_listener(store, usenet, api_password):
    dashboard = os.environ.get("BRIDGE_DASHBOARD_API", "0")
    if dashboard == "0":
        yield None
        return
    if dashboard != "1":
        sys.exit("Bridge status configuration unavailable")
    try:
        address = status_address()
        config = dashboard_config(api_password, usenet)
    except (OSError, KeyError, ValueError):
        sys.exit("Bridge status configuration unavailable")
    try:
        server = StatusServer(address, StatusHandler)
    except OSError:
        sys.exit("Bridge status listener unavailable")
    with server:
        server.dashboard_token, server.credentials, server.bridge_version = config
        server.store = store
        server.usenet = usenet
        worker = threading.Thread(target=server.serve_forever, args=(0.1,), daemon=True)
        try:
            worker.start()
        except RuntimeError:
            sys.exit("Bridge status listener unavailable")
        try:
            yield server
        finally:
            server.shutdown()
            worker.join()


# --- Read-only staging audit. Never construct a store or run recovery here.

AUDIT_MAX_BYTES = 16 * 1024 * 1024
AUDIT_MAX_ENTRIES = 100_000
AUDIT_MAX_DEPTH = 32
AUDIT_MAX_TARGET_BYTES = 16 * 1024 * 1024


class AuditInputChanged(Exception):
    """The report cannot retain evidence collected from a changing tree."""


@contextlib.contextmanager
def audit_directory(name, *, parent, verify, check_times=True):
    with open_directory(name, parent=parent) as fd:
        if not verify:
            yield fd
            return
        before = os.fstat(fd)
        try:
            yield fd
        finally:
            # Recheck the parent's binding, not just the still-open descriptor.
            try:
                after = os.stat(name, dir_fd=parent, follow_symlinks=False)
            except OSError as exc:
                raise AuditInputChanged from exc
            if not os.path.samestat(before, after) or (
                check_times
                and (
                    before.st_mtime_ns != after.st_mtime_ns
                    or before.st_ctime_ns != after.st_ctime_ns
                )
            ):
                raise AuditInputChanged


@contextlib.contextmanager
def audit_root(path, *, excluded=(), verify=False):
    # O_NOFOLLOW protects only the last component of each open.
    if len(path.parts) > 64:
        raise OverflowError
    with contextlib.ExitStack() as stack:
        parent = None
        for index, part in enumerate(path.parts or (".",)):
            if part == "..":
                raise ValueError("invalid root")
            parent = stack.enter_context(
                audit_directory(
                    part,
                    parent=parent,
                    # Retain each binding until its children finish. Only the
                    # scanned root needs stable contents, not its ancestors.
                    verify=verify and parent is not None,
                    check_times=index == len(path.parts) - 1,
                )
            )
            if excluded and any(
                os.path.samestat(os.fstat(parent), item) for item in excluded
            ):
                raise ValueError("overlapping roots")
        yield parent


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate journal key")
    return fields


def read_journal(journal, *, directory=None, single_link=False):
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    with os.fdopen(os.open(journal, flags, dir_fd=directory), "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or (single_link and info.st_nlink != 1):
            raise ValueError("invalid journal")
        data = stream.read(AUDIT_MAX_BYTES + 1)
    if len(data) > AUDIT_MAX_BYTES:
        raise OSError("journal size limit")
    return data


@contextlib.contextmanager
def audit_journal_binding(state, name):
    """Cover in-place writes, which need not change the state directory's times."""

    def stamp():
        try:
            info = os.stat(name, dir_fd=state, follow_symlinks=False)
        except FileNotFoundError:
            return None
        return (
            info.st_dev,
            info.st_ino,
            info.st_nlink,
            info.st_size,
            info.st_mtime_ns,
            info.st_ctime_ns,
        )

    before = stamp()
    try:
        yield
    finally:
        try:
            if stamp() != before:
                raise AuditInputChanged
        except OSError as exc:
            raise AuditInputChanged from exc


def nzb_repeat_counts(jobs, records):
    # One immutable Core release must agree on every filename and size,
    # regardless of response order or the application that submitted it.
    selections = {}
    for record in records.values():
        release, files = record["id"], record["files"]
        if selections.setdefault(release, files) != files:
            selections[release] = None

    reasons = {
        "Completed": ("",),
        "Queued": ("",),
        "Paused": (USENET_TEMPORARY, USENET_INTERRUPTED),
    }
    groups = {category: {} for category in USENET_CATEGORIES}
    categories = {}
    for category, manifests in groups.items():
        digests = set()
        total = verified = 0
        for uid, job in jobs.items():
            if job["category"] != category:
                continue
            total += 1
            digests.add(job["digest"])
            record = records.get(uid)
            if (
                not record
                or selections[record["id"]] is None
                or job["fail_message"] not in reasons.get(job["status"], ())
                or (job["status"] != "Completed" and job["bytes"])
            ):
                continue
            verified += 1
            manifests.setdefault(record["id"], set()).add(job["digest"])
        categories[category] = {
            "jobs": total,
            "verified_jobs": verified,
            "unknown_jobs": total - verified,
            "same_digest_jobs": total - len(digests),
            "manifest_groups": len(manifests),
            "repeated_groups": sum(len(values) > 1 for values in manifests.values()),
            "extra_distinct_uploads": sum(
                len(values) - 1 for values in manifests.values()
            ),
        }
    owners = Counter(release for manifests in groups.values() for release in manifests)
    for category, manifests in groups.items():
        categories[category]["shared_groups"] = sum(
            owners[key] > 1 for key in manifests
        )
    return categories


def show_nzb_repeats():
    """Only the current Usenet journal and its optional, bound evidence."""
    try:
        if (
            STATE_DIR.anchor != "/"
            or len(STATE_DIR.parts) < 2
            or STATE_DIR.parts[1] in ("dev", "proc", "sys")
        ):
            raise ValueError
        with (
            audit_root(STATE_DIR, verify=True) as state,
            audit_journal_binding(state, "usenet.json"),
            audit_journal_binding(state, MANIFEST_FILE),
        ):
            jobs = Usenet.parse_jobs(
                read_journal("usenet.json", directory=state, single_link=True)
            )
            try:
                records, _ = read_manifests(state, jobs)
            except MANIFEST_ERRORS:
                records = {}
            categories = nzb_repeat_counts(jobs, records)
        status = (
            "partial"
            if any(row["unknown_jobs"] for row in categories.values())
            else "ok"
        )
    except (*MANIFEST_ERRORS, OverflowError, AuditInputChanged):
        status, categories = "incomplete", {}
    print(
        json.dumps(
            {"version": 1, "status": status, "categories": categories}, sort_keys=True
        )
    )
    return 0 if status == "ok" else 2


def audit_references(state, journal, categories, *, strict=False):
    data = read_journal(journal, directory=state, single_link=strict)
    if strict:
        rows = json.loads(
            data.decode(),
            object_pairs_hook=unique_fields,
            parse_constant=finite_number,
            parse_float=finite_number,
        )
    else:
        rows = json.loads(data, object_pairs_hook=unique_fields)
    refs = {category: {} for category in categories}
    if journal == "usenet.json":
        for job in Usenet.validate_jobs(rows).values():
            if job["status"] == "Completed":
                refs[job["category"]][job_folder(job).name] = set()
        return refs

    for key, job in rows.items():
        if strict and not valid_torrent_row(key, job):
            raise ValueError("invalid torrent row")
        category = job["category"]
        if (
            not re.fullmatch("[a-f0-9]{40}", key)
            or job["hash"] != key
            or category not in refs
        ):
            raise ValueError("invalid torrent")
        if (
            job["state"] in ("error", "metaDL", "checkingDL", "stoppedDL")
            and "content_path" not in job
            and "files" not in job
        ):
            continue
        folder = Path(job["content_path"])
        if (
            job["state"] != "stoppedUP"
            or folder.parent != LINK_ROOT / category
            or folder.name == ".."
            or "\x00" in folder.name
            or str(folder) != job["content_path"]
            or not isinstance(job["files"], list)
            or not job["files"]
        ):
            raise ValueError("invalid torrent folder")
        # A legacy folder can be shared. Count each referenced name once.
        names = refs[category].setdefault(folder.name, set())
        for entry in job["files"]:
            name = entry["name"]
            if name in ("", ".", "..") or Path(name).name != name or "\x00" in name:
                raise ValueError("invalid torrent link")
            names.add(name)
    return refs


@contextlib.contextmanager
def audit_errors(counts):
    try:
        yield
    except OSError as exc:
        unsafe = exc.errno in (errno.ELOOP, errno.ENOTDIR, errno.EISDIR, errno.EINVAL)
        counts["unsafe" if unsafe else "unreadable"] += 1
    except (ValueError, KeyError, TypeError, AttributeError, RecursionError):
        counts["unsafe"] += 1


def audit_entries(fd, counts):
    with os.scandir(fd) as entries:
        for entry in entries:
            counts["entries"] += 1
            if counts["entries"] > AUDIT_MAX_ENTRIES:
                raise OverflowError
            yield entry.name


def audit_virtual_target(target):
    """Only direct, canonical virtual media targets can give positive evidence."""
    relative = target.removeprefix(f"{CLOUD_ROOT}/")
    parts = relative.split("/")
    if (
        relative == target
        or not relative.isprintable()
        or "\\" in relative
        or any(
            not part or part.startswith(".") or len(part.encode()) > 255
            for part in parts
        )
    ):
        return False
    if parts[0] == "usenet":
        return (
            len(parts) == 3
            and re.fullmatch("[a-f0-9]{64}", parts[1]) is not None
            and parts[-1].lower().endswith((".mkv", ".mp4"))
        )
    return (
        len(parts) >= 2
        and parts[0] in ("movies", "tv")
        and parts[-1].lower().endswith((".mkv", ".mp4", ".avi", ".mov", ".m4v"))
    )


def audit_target(fd, name, entry):
    if not stat.S_ISLNK(entry.st_mode):
        raise ValueError("invalid audit link")
    target = os.readlink(name, dir_fd=fd)
    after = os.stat(name, dir_fd=fd, follow_symlinks=False)
    if not os.path.samestat(entry, after) or entry.st_ctime_ns != after.st_ctime_ns:
        raise ValueError("changed audit link")
    return target


def audit_library(root, excluded):
    """Collect link text only. Discard partial results on traversal errors."""
    targets = set()
    budget = Counter()
    device = os.fstat(root).st_dev

    def visit(fd, depth):
        info = os.fstat(fd)
        if info.st_dev != device or any(
            os.path.samestat(info, item) for item in excluded
        ):
            raise ValueError("unsafe library subtree")
        for name in audit_entries(fd, budget):
            entry = os.stat(name, dir_fd=fd, follow_symlinks=False)
            if stat.S_ISDIR(entry.st_mode):
                if entry.st_dev != device:
                    raise ValueError("unsafe library subtree")
                if depth >= AUDIT_MAX_DEPTH:
                    raise OverflowError
                with audit_directory(name, parent=fd, verify=True) as child:
                    if not os.path.samestat(entry, os.fstat(child)):
                        raise ValueError("changed library subtree")
                    visit(child, depth + 1)
            elif stat.S_ISLNK(entry.st_mode):
                target = audit_target(fd, name, entry)
                if audit_virtual_target(target) and target not in targets:
                    budget["bytes"] += len(os.fsencode(target))
                    if budget["bytes"] > AUDIT_MAX_TARGET_BYTES:
                        raise OverflowError
                    targets.add(target)

    visit(root, 0)
    return targets


class StagingReport:
    """Fixed groups only. No path, timestamp, target or job identifier is emitted."""

    def __init__(self, library):
        self.library = library
        self.status = "not_requested" if library is None else "incomplete"
        self.now = time.time_ns()
        self.targets = set()
        self.groups = Counter()

    def validate_roots(self):
        roots = [STATE_DIR, LINK_ROOT, Path(CLOUD_ROOT)]
        if self.library is not None:
            library = Path(self.library)
            if str(library) != self.library:
                raise ValueError("noncanonical library root")
            roots.append(library)
        for i, root in enumerate(roots):
            if (
                root.anchor != "/"
                or len(root.parts) < 2
                or root.parts[1] in ("proc", "dev", "sys")
                or ".." in root.parts
                or any(
                    root.is_relative_to(other) or other.is_relative_to(root)
                    for other in roots[:i]
                )
            ):
                raise ValueError("unsafe audit root")

    def scan(self, state, root, counts):
        if self.library is None:
            return
        excluded = os.fstat(state), os.fstat(root)
        try:
            with (
                audit_root(
                    Path(self.library), excluded=excluded, verify=True
                ) as library,
                audit_errors(counts),
            ):
                self.targets = audit_library(library, excluded)
                self.status = "scanned"
        except AuditInputChanged:
            self.targets.clear()
            self.status = "incomplete"
            counts["unsafe"] += 1
        except (FileNotFoundError, PermissionError, OverflowError):
            counts["unreadable"] += 1

    def record(self, category, kind, journal, *, mtime=0, target=None, count=1):
        if not count:
            return
        age = "unknown"
        if 0 < mtime <= self.now:
            days = (self.now - mtime) // (86400 * 10**9)
            age = ("under_1d", "1_to_6d", "7_to_29d", "30d_or_more")[
                (days >= 1) + (days >= 7) + (days >= 30)
            ]
        library = "matched" if target in self.targets else "unknown"
        self.groups[category, kind, age, journal, library] += count

    def output(self, counts):
        rows = [
            {
                "category": category,
                "kind": kind,
                "age": age,
                "journal": journal,
                "library": library,
                "count": n,
            }
            for (category, kind, age, journal, library), n in sorted(
                self.groups.items()
            )
        ]
        return {"version": 1, "counts": counts, "library": self.status, "rows": rows}


def audit_links(fd, names, category, counts, report):
    usenet = category in USENET_CATEGORIES
    # Usenet records only the completed folder, so individual names are unknown.
    seen = False
    for name in audit_entries(fd, counts):
        seen = True
        referenced = names is not None and name in names
        if referenced:
            names.remove(name)
        with audit_errors(counts):
            if report is not None:
                info = os.stat(name, dir_fd=fd, follow_symlinks=False)
                target = audit_target(fd, name, info)
            else:
                target = os.readlink(name, dir_fd=fd)
            prefix = f"{CLOUD_ROOT}/usenet/" if usenet else f"{CLOUD_ROOT}/"
            relative = target.removeprefix(prefix)
            if (
                relative == target
                or not relative
                or relative.startswith("/")
                or ".." in Path(relative).parts
            ):
                raise ValueError("invalid staging link")
            if report is not None:
                match = "matched" if referenced else "unmatched"
                if usenet and names is not None:
                    match = "folder_only"
                report.record(
                    category, "link", match, mtime=info.st_mtime_ns, target=target
                )
            if usenet and names is not None:
                counts["observed_usenet_links"] += 1
            else:
                counts["referenced_links" if referenced else "unreferenced_links"] += 1
    if names is not None:
        if report is not None:
            report.record(category, "link", "missing", count=len(names))
        counts["missing_links"] += len(names)
        if usenet and not seen:
            counts["empty_usenet_folders"] += 1


def audit_category(root, category, refs, counts, report):
    with contextlib.ExitStack() as stack:
        try:
            parent = stack.enter_context(
                audit_directory(category, parent=root, verify=report is not None)
            )
        except FileNotFoundError:
            pass
        else:
            for folder in audit_entries(parent, counts):
                names = refs.pop(folder, None)
                with (
                    audit_errors(counts),
                    audit_directory(
                        folder, parent=parent, verify=report is not None
                    ) as fd,
                ):
                    key = (
                        "unreferenced_folders"
                        if names is None
                        else "referenced_folders"
                    )
                    counts[key] += 1
                    if report is not None:
                        match = "unmatched" if names is None else "matched"
                        report.record(
                            category, "folder", match, mtime=os.fstat(fd).st_mtime_ns
                        )
                    audit_links(fd, names, category, counts, report)
    missing = sum(map(len, refs.values()))
    counts["missing_folders"] += len(refs)
    counts["missing_links"] += missing
    if report is not None:
        report.record(category, "folder", "missing", count=len(refs))
        report.record(category, "link", "missing", count=missing)


def check_staging(report=None):
    counts = Counter()
    try:
        with audit_errors(counts), contextlib.ExitStack() as stack:
            if report is not None:
                report.validate_roots()
            state = stack.enter_context(
                audit_root(STATE_DIR, verify=report is not None)
            )
            journals = (
                ("torrents.json", CATEGORIES),
                ("usenet.json", USENET_CATEGORIES),
            )
            if report is not None:
                for journal, _ in journals:
                    stack.enter_context(audit_journal_binding(state, journal))
            excluded = (os.fstat(state),) if report is not None else ()
            root = stack.enter_context(
                audit_root(LINK_ROOT, excluded=excluded, verify=report is not None)
            )
            if report is not None:
                report.scan(state, root, counts)
            for journal, categories in journals:
                with audit_errors(counts):
                    try:
                        refs = audit_references(
                            state, journal, categories, strict=report is not None
                        )
                    except FileNotFoundError:
                        if journal != "usenet.json" or usenet_enabled():
                            raise
                        # An installation without Usenet need not have this journal.
                        for category in categories:
                            with contextlib.suppress(FileNotFoundError):
                                info = os.stat(
                                    category, dir_fd=root, follow_symlinks=False
                                )
                                counts[
                                    "unreadable"
                                    if stat.S_ISDIR(info.st_mode)
                                    else "unsafe"
                                ] += 1
                                break
                        continue
                    for category in categories:
                        with audit_errors(counts):
                            audit_category(
                                root, category, refs[category], counts, report
                            )
    except AuditInputChanged:
        # Changed state or staging invalidates the grouped and overall counts.
        counts = Counter(unsafe=counts["unsafe"] + 1, unreadable=counts["unreadable"])
        report.groups.clear()
        if report.library is not None:
            report.status = "incomplete"
    except OverflowError:
        counts["unreadable"] += 1

    discrepancies = (
        "missing_folders",
        "unreferenced_folders",
        "missing_links",
        "unreferenced_links",
        "empty_usenet_folders",
    )
    fields = (
        "referenced_folders",
        "missing_folders",
        "unreferenced_folders",
        "referenced_links",
        "missing_links",
        "unreferenced_links",
        "observed_usenet_links",
        "empty_usenet_folders",
        "unsafe",
        "unreadable",
    )
    if report is None:
        print(" ".join(f"{key}={counts[key]}" for key in fields))
    else:
        print(
            json.dumps(
                report.output({key: counts[key] for key in fields}), sort_keys=True
            )
        )
    if counts["unsafe"] or counts["unreadable"]:
        return 2
    return int(any(counts[key] for key in discrepancies))


# --- Offline preview of completed Usenet attempts. No live observations. -----------


def preview_entries(fd, wanted, budget):
    """Match exact directory spellings, including on case-insensitive volumes."""
    keys = {folded_name(name): name for name in wanted}
    present, aliases = set(), set()
    extra = 0
    for name in audit_entries(fd, budget):
        expected = keys.get(folded_name(name))
        if expected is None:
            extra += 1
        elif name != expected or name in present:
            aliases.add(expected)
        else:
            present.add(name)
    for name in keys.values():
        if name in present or name in aliases:
            continue
        # The filesystem may equate other spellings beyond NFC and case.
        with contextlib.suppress(FileNotFoundError):
            os.stat(name, dir_fd=fd, follow_symlinks=False)
            aliases.add(name)
    return present, aliases, extra


def preview_folder(fd, targets, budget, counts):
    present, aliases, extra = preview_entries(fd, targets, budget)
    if aliases or extra:
        counts["aliases"] += len(aliases)
        counts["unexpected"] += extra
        return []
    issues = Counter()
    for name in present:
        info = os.stat(name, dir_fd=fd, follow_symlinks=False)
        if not stat.S_ISLNK(info.st_mode) or info.st_nlink != 1:
            issues["conflicts"] += 1
            continue
        target = audit_target(fd, name, info)
        budget["bytes"] += len(os.fsencode(target))
        if budget["bytes"] > AUDIT_MAX_TARGET_BYTES:
            raise OverflowError
        if not audit_virtual_target(target) or not target.startswith(
            f"{CLOUD_ROOT}/usenet/"
        ):
            issues["unverified_targets"] += 1
        elif target != targets[name]:
            issues["wrong_targets"] += 1
    if issues:
        counts.update(issues)
        return []
    counts["matched_links"] += len(present)
    return sorted(targets.keys() - present)


def preview_category(parent, folders, budget, counts, selected):
    present, aliases, _ = preview_entries(parent, folders, budget)
    counts["aliases"] += len(aliases)
    names = []
    for folder, record in folders.items():
        if folder in aliases:
            continue
        if folder not in present:
            counts["missing_folders"] += 1
            missing = sorted(record["files"])
        else:
            info = os.stat(folder, dir_fd=parent, follow_symlinks=False)
            if not stat.S_ISDIR(info.st_mode) or info.st_dev != os.fstat(parent).st_dev:
                counts["conflicts"] += 1
                continue
            with audit_directory(folder, parent=parent, verify=True) as fd:
                missing = preview_folder(
                    fd, link_targets(manifest_paths(record)), budget, counts
                )
        counts["missing_links"] += len(missing)
        if selected:
            names = missing
    return names


def preview_attempts(state, root, selected, counts):
    jobs = Usenet.parse_jobs(
        read_journal("usenet.json", directory=state, single_link=True)
    )
    try:
        records, _ = read_manifests(state, jobs)
    except MANIFEST_ERRORS:
        records = {}
    folders = {}
    if selected and selected not in jobs:
        counts["unknown_jobs"] += 1
    for uid, job in jobs.items():
        if selected and uid != selected:
            continue
        if job["status"] != "Completed":
            if job["status"] == "Paused":
                counts["held"] += 1
            elif selected or job["status"] == "Queued":
                counts["unknown_jobs"] += 1
            continue
        counts["completed"] += 1
        record = records.get(uid)
        if not record or job["fail_message"]:
            counts["unknown_jobs"] += 1
            continue
        category = folders.setdefault(job["category"], {})
        category[job_folder(job).name] = record

    budget = Counter()
    names = []
    if folders:
        present, aliases, _ = preview_entries(root, folders, budget)
        for category, attempts in folders.items():
            if category in aliases:
                counts["aliases"] += len(attempts)
                continue
            if category not in present:
                raise ValueError
            with audit_directory(category, parent=root, verify=True) as parent:
                names = preview_category(parent, attempts, budget, counts, selected)
    return names


def usenet_link_preview(single):
    counts = Counter()
    try:
        selected = None
        if single:
            selected = sys.stdin.read(34).removesuffix("\n").lower()
            if not re.fullmatch("[a-f0-9]{32}", selected):
                raise ValueError
        StagingReport(None).validate_roots()
        if str(Path(CLOUD_ROOT)) != CLOUD_ROOT:
            raise ValueError
        with (
            audit_root(STATE_DIR, verify=True) as state,
            audit_journal_binding(state, "usenet.json"),
            audit_journal_binding(state, MANIFEST_FILE),
            audit_root(LINK_ROOT, excluded=(os.fstat(state),), verify=True) as root,
        ):
            names = preview_attempts(state, root, selected, counts)
    except (*MANIFEST_ERRORS, OverflowError, AuditInputChanged):
        counts = Counter(incomplete=1)

    uncertain = (
        "unknown_jobs",
        "held",
        "aliases",
        "unexpected",
        "conflicts",
        "wrong_targets",
        "unverified_targets",
        "incomplete",
    )
    fields = (
        "completed",
        "matched_links",
        "missing_folders",
        "missing_links",
        *uncertain,
    )
    report = {"version": 1, "counts": {key: counts[key] for key in fields}}
    code = (
        2 if any(counts[key] for key in uncertain) else int(counts["missing_links"] > 0)
    )
    if single and code != 2:
        # A valid basename can contain a private job or release identifier.
        visible = [name for name in names if not re.search("[a-fA-F0-9]{32}", name)]
        report["missing_basenames"] = visible
        report["withheld"] = len(names) - len(visible)
    print(json.dumps(report, sort_keys=True))
    return code


# --- Read-only interruption evidence. No client calls or mount reads. -----------------

OBSERVE_JOBS = 32
OBSERVE_BYTES = 4 * 1024 * 1024
OBSERVE_ENTRIES = 10000
OBSERVE_ERRORS = (
    *MANIFEST_ERRORS,
    OverflowError,
    http.client.HTTPException,
    AuditInputChanged,
)


def interruption(job):
    return (
        job.get("state") == "error"
        and job.get("message") in (TORRENT_INTERRUPTED, LEGACY_INTERRUPTED)
    ) or (
        job.get("status") == "Paused" and job.get("fail_message") == USENET_INTERRUPTED
    )


def local_catalog(deadline, *, release=None, kind=None):
    """Fixed Core routes only. Never follow redirects or query a provider."""
    url = urllib.parse.urlsplit(FLODNI_URL)
    headers = flodni_auth()
    timeout = min(2, deadline - time.monotonic())
    if (
        not headers
        or timeout <= 0
        or url.scheme not in ("http", "https")
        or not url.hostname
        or url.username is not None
        or url.fragment
        or url.query
    ):
        raise ValueError
    client = (
        http.client.HTTPSConnection
        if url.scheme == "https"
        else http.client.HTTPConnection
    )
    base = url.path.rstrip("/") + "/api/library/"
    with contextlib.closing(client(url.netloc, timeout=timeout)) as conn:
        if release is not None:
            conn.request(
                "POST",
                base + "nzb/lookup",
                json.dumps({"id": release}).encode(),
                {"Content-Type": "application/json", **headers},
            )
        else:
            conn.request("GET", base + "list?type=" + kind, headers=headers)
        with conn.getresponse() as reply:
            if (
                release is not None
                and reply.status == 404
                and _nzb_reply(reply, deadline) == {"status": "absent"}
            ):
                return None
            if reply.status != 200:
                raise ValueError
            result = _nzb_reply(
                reply, deadline, NZB_REPLY_LIMIT if release else OBSERVE_BYTES
            )
            if result is None:
                raise ValueError
            return result


def torrent_catalog(category, deadline):
    kind = "tv" if category == "sonarr-cloud" else "movies"
    rows = local_catalog(deadline, kind=kind)
    if not isinstance(rows, list) or len(rows) > 16384:
        raise ValueError
    paths, owners = {}, {}
    for row in rows:
        key, path = row["hash"], row["fuse_path"]
        if (
            not re.fullmatch("[a-fA-F0-9]{40}", key)
            or not path.startswith(kind + "/")
            or not audit_virtual_target(f"{CLOUD_ROOT}/{path}")
            or any(
                type(row[k]) is not int or not 0 < row[k] < 2**63
                for k in ("file_index", "size")
            )
        ):
            raise ValueError
        key = key.lower()
        owned = paths.setdefault(key, set())
        if path in owners:
            paths[owners[path]] = paths[key] = None
        elif owned is not None:
            owned.add(path)
        owners[path] = key
    return paths


def usenet_observation(record, deadline):
    try:
        answer = local_catalog(deadline, release=record["id"])
        if answer is None:
            return "absent"
        _, _, selection = manifest_selection(answer)
        if selection["id"] != record["id"] or selection["files"] != record["files"]:
            return "conflict"
        return "matched"
    except OBSERVE_ERRORS:
        return "unknown"


def staged_links(parent, folder, budget):
    links = {}
    with audit_directory(folder, parent=parent, verify=True) as fd:
        for name in audit_entries(fd, budget):
            if budget["entries"] > OBSERVE_ENTRIES:
                raise OverflowError
            entry = os.stat(name, dir_fd=fd, follow_symlinks=False)
            target = audit_target(fd, name, entry)
            budget["bytes"] += len(target.encode())
            if budget["bytes"] > OBSERVE_BYTES:
                raise OverflowError
            links[name] = target
    check_unambiguous(links)
    return links


def staged_evidence(job, expected, owned, budget):
    """Link text proves a mapping, never availability or which caller made it."""
    if not expected:
        return "unknown"
    category = job["category"]
    torrent = category in CATEGORIES
    try:
        with (
            audit_root(LINK_ROOT, verify=True) as root,
            audit_directory(category, parent=root, verify=True) as parent,
        ):
            if not torrent:
                folder = interrupted_folder(parent, job, budget)
                if folder is None:
                    return "absent"
                links = staged_links(parent, folder, budget)
                return "matched" if links == link_targets(expected) else "conflict"

            # A metaDL row has no saved folder. A title or a short suffix
            # cannot establish a match. Compare every exact target from Core.
            targets = {f"{CLOUD_ROOT}/{path}" for path in expected}
            found = False
            seen = set()
            for folder in audit_entries(parent, budget):
                if budget["entries"] > OBSERVE_ENTRIES:
                    raise OverflowError
                key = folded_name(folder)
                if key in seen:
                    return "conflict"
                seen.add(key)
                links = staged_links(parent, folder, budget)
                if targets.isdisjoint(links.values()):
                    continue
                if (
                    found
                    or (category, key) in owned
                    or not re.fullmatch(r".+\.[0-9a-f]{32}", folder)
                    or len(links) != len(targets)
                    or set(links.values()) != targets
                    or any(
                        not matches_torrent_link(
                            job, name, target.removeprefix(f"{CLOUD_ROOT}/")
                        )
                        for name, target in links.items()
                    )
                ):
                    return "conflict"
                found = True
            return "matched" if found else "absent"
    except OSError as error:
        return "conflict" if error.errno in (errno.ENOTDIR, errno.ELOOP) else "unknown"
    except ValueError:
        return "conflict"
    except (OverflowError, AuditInputChanged):
        return "unknown"


def observe_interruptions(torrents, news, records, selected):
    counts, catalogs, budget = Counter(), {}, Counter()
    owned = {
        (job["category"], folded_name(Path(job["content_path"]).name))
        for job in torrents.values()
        if "content_path" in job
    }
    deadline = time.monotonic() + 10
    remaining = OBSERVE_JOBS
    for jobs, action in ((torrents, "review"), (news, "hold")):
        for key, job in jobs.items():
            if not interruption(job) or (selected is not None and key != selected):
                continue
            category = job["category"]
            core = staging = "unknown"
            if remaining and time.monotonic() < deadline:
                remaining -= 1
                expected = None
                if action == "review":
                    if category not in catalogs:
                        try:
                            catalogs[category] = torrent_catalog(category, deadline)
                        except OBSERVE_ERRORS:
                            catalogs[category] = None
                    catalog = catalogs[category]
                    if catalog is not None:
                        expected = catalog.get(key)
                        core = (
                            "matched"
                            if expected
                            else "conflict"
                            if key in catalog
                            else "absent"
                        )
                elif key in records:
                    record = records[key]
                    core = usenet_observation(record, deadline)
                    expected = manifest_paths(record)
                staging = staged_evidence(job, expected, owned, budget)
            counts[category, action, core, staging] += 1
    return {
        "status": "ok",
        "groups": [
            {
                "category": category,
                "action": action,
                "core": core,
                "staging": staging,
                "count": n,
            }
            for (category, action, core, staging), n in sorted(counts.items())
        ],
    }


def interrupted_report(selected=None, *, include_usenet=True):
    # No writer locks across HTTP. A racing journal publication invalidates
    # the whole report rather than assigning a result to a later attempt.
    try:
        with audit_root(STATE_DIR) as state, contextlib.ExitStack() as stack:

            def snapshot(name, parse):
                stack.enter_context(audit_journal_binding(state, name))
                try:
                    return parse(read_journal(name, directory=state, single_link=True))
                except FileNotFoundError:
                    return {}

            torrents = snapshot("torrents.json", parse_torrents)
            news = snapshot("usenet.json", Usenet.parse_jobs) if include_usenet else {}
            records = {}
            if news:
                stack.enter_context(audit_journal_binding(state, MANIFEST_FILE))
                with contextlib.suppress(*MANIFEST_ERRORS):
                    records, _ = read_manifests(state, news)
            result = observe_interruptions(torrents, news, records, selected)
            if not os.path.samestat(
                os.fstat(state), os.stat(STATE_DIR, follow_symlinks=False)
            ):
                raise AuditInputChanged
            return result
    except OBSERVE_ERRORS:
        return {"status": "incomplete", "groups": []}


def observe_at_startup(store, news):
    # Called once before serving, after both recovery saves. A slow or
    # unavailable Core must not delay either client or change its answers.
    if not (
        any(map(interruption, store.torrents.values()))
        or news
        and any(map(interruption, news.jobs.values()))
    ):
        return

    def observe():
        try:
            result = interrupted_report(include_usenet=news is not None)
            log("Interrupted submissions " + json.dumps(result, sort_keys=True))
        except OBSERVE_ERRORS:
            log("Interrupted submission evidence unavailable")

    try:
        threading.Thread(target=observe, daemon=True).start()
    except RuntimeError:
        log("Interrupted submission evidence unavailable")


def staged_jobs(offset, limit):
    """Page original staged rows under one journal lock at a time.

    Empty slots advance the cursor past unstaged jobs without retaining
    their mutable rows or scanning ahead to fill a batch.
    """
    batch = []
    for source, field in ((Bridge.store, "torrents"), (Bridge.usenet, "jobs")):
        if source is None or len(batch) == limit:
            break
        with source.lock:
            rows = getattr(source, field)
            if offset >= len(rows):
                offset -= len(rows)
                continue
            window = islice(rows.values(), offset, offset + limit - len(batch))
            batch.extend(job if _history_eligible(job) else None for job in window)
            offset = 0
    return batch


class _StopServing(Exception):
    """Leave serve_forever at its normal poll, never from a signal handler."""


class BridgeServer(ThreadingHTTPServer):
    stop_requested = False

    def request_stop(self, _signum, _frame):
        self.stop_requested = True

    def service_actions(self):
        # shutdown() would wait for this same thread to leave serve_forever.
        if self.stop_requested:
            raise _StopServing

    def handle_error(self, request, client_address):
        log("Bridge connection failed")


def main(args):
    if args == ["--version"]:
        try:
            print(Path(__file__).with_name("VERSION").read_text().strip())
        except OSError:
            sys.exit("Bridge VERSION unavailable")
        return
    if args == ["--nzb-repeats"]:
        sys.exit(show_nzb_repeats())
    if args == ["--stats"]:
        return show_counts()
    usage = (
        "flodni-bridge --nzb-repeats\n"
        "flodni-bridge [--version | --stats | --interrupted-report [--job-stdin] | --check-staging | "
        "--staging-report [--library-root PATH] | --usenet-link-preview [--job-stdin] | "
        "--check-usenet [--require-archive-key]]"
    )
    if args in (["-h"], ["--help"]):
        print(usage)
        return
    if args in (["--interrupted-report"], ["--interrupted-report", "--job-stdin"]):
        selected = None
        if len(args) == 2:
            selected = sys.stdin.readline(43).removesuffix("\n").lower()
            if not re.fullmatch("[a-f0-9]{32}(?:[a-f0-9]{8})?", selected):
                sys.exit("Invalid job selection")
        print(json.dumps(interrupted_report(selected), sort_keys=True))
        return
    if args in (["--usenet-link-preview"], ["--usenet-link-preview", "--job-stdin"]):
        sys.exit(usenet_link_preview(len(args) == 2))
    if args == ["--check-staging"]:
        sys.exit(check_staging())
    if args == ["--staging-report"] or (
        len(args) == 3 and args[:2] == ["--staging-report", "--library-root"]
    ):
        sys.exit(check_staging(StagingReport(args[2] if len(args) == 3 else None)))
    if args in (["--check-usenet"], ["--check-usenet", "--require-archive-key"]):
        if not check_running_usenet(require_archive_key=len(args) == 2):
            sys.exit("Running Usenet bridge or Flodni capability unavailable")
        return
    if args:
        sys.exit(f"Usage: {usage}")
    history = os.environ.get("BRIDGE_CLIENT_HISTORY", "0")
    if history not in ("0", "1"):
        sys.exit("Invalid BRIDGE_CLIENT_HISTORY setting")
    queue_checks = os.environ.get("BRIDGE_CLIENT_QUEUE", "0")
    if queue_checks not in ("0", "1") or (queue_checks == "1" and history != "1"):
        sys.exit(
            "Invalid BRIDGE_CLIENT_QUEUE setting. Requires BRIDGE_CLIENT_HISTORY=1"
        )
    if TORRENT_FAIRNESS not in ("0", "1"):
        sys.exit("Invalid BRIDGE_TORRENT_FAIRNESS setting")
    if TORRENT_READINESS not in ("0", "observe", "mounted", "enforce"):
        sys.exit("Invalid BRIDGE_TORRENT_READINESS setting")
    if TORRENT_READINESS == "enforce":
        # Match cloud-import before Path discards literal dot components.
        for root in (LINK_ROOT_RAW, CLOUD_ROOT_RAW):
            if not root.rstrip("/").startswith("/") or {".", ".."} & set(
                root.split("/")
            ):
                sys.exit("Invalid torrent readiness roots")
    try:
        port = bridge_port()
    except ValueError:
        sys.exit("Bridge listener unavailable")
    # Both journals are atomically replaced. Lock their stable parent for
    # the whole server lifetime, including startup recovery and staging.
    with contextlib.ExitStack() as startup, contextlib.ExitStack() as lifetime:
        try:
            STATE_DIR.mkdir(parents=True, exist_ok=True)
            directory = os.open(STATE_DIR, os.O_DIRECTORY | os.O_NOFOLLOW)
            startup.callback(os.close, directory)
            fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            sys.exit("Bridge state directory already in use")
        except OSError:
            sys.exit("Bridge state lock unavailable")
        server = start_server(port, directory)
        lifetime.callback(server.server_close)
        if (
            threading.current_thread() is threading.main_thread()
            and signal.getsignal(signal.SIGTERM) == signal.SIG_DFL
        ):
            # Keep repeated stops harmless through the writer's bounded drain.
            previous = signal.signal(signal.SIGTERM, server.request_stop)
            lifetime.callback(signal.signal, signal.SIGTERM, previous)
        lifetime.enter_context(
            status_listener(Bridge.store, Bridge.usenet, Bridge.password)
        )
        if TORRENT_READINESS == "mounted":
            try:
                Bridge.store.readiness = lifetime.enter_context(
                    MountedObserver(Bridge.store)
                )
            except RuntimeError:
                log("Torrent mounted observer unavailable")
        elif TORRENT_READINESS == "enforce":
            gate = Bridge.store.gate
            try:
                lifetime.enter_context(gate.checks)
                gate.thread.start()
                lifetime.callback(gate.close)
            except RuntimeError:
                sys.exit("Bridge torrent readiness unavailable")
        if history == "1":
            observer = ClientHistoryObserver(
                staged_jobs, count_client_history, queue_checks=queue_checks == "1"
            )
            try:
                observer.start()
            except RuntimeError:
                sys.exit("Bridge client history unavailable")
            Bridge.history = observer
        # Daemon writers can outlive serve_forever() during exception
        # handling. Only the OS may close this descriptor after startup.
        startup.pop_all()
        if not Bridge.submissions.degraded:
            lifetime.enter_context(Bridge.submissions.writer())
        if Bridge.usenet is not None and not Bridge.usenet.activity.degraded:
            lifetime.enter_context(Bridge.usenet.activity.writer())
        try:
            observe_at_startup(Bridge.store, Bridge.usenet)
            log(f"Bridge listening on port {port}")
            server.serve_forever()
        except _StopServing:
            pass
        finally:
            observer, Bridge.history = Bridge.history, None
            if observer and not observer.close():
                log("Client history worker still draining at shutdown")


def start_server(port, directory):
    # Validate all rows under the writer lock before initializing statistics,
    # creating staging directories or recovering either journal.
    try:
        store = Store(STATE_DIR / "torrents.json", recover=False)
    except (OSError, ValueError, RecursionError):
        sys.exit("Bridge torrent state unavailable")
    Bridge.counts = DailyCounts(directory)
    Bridge.submissions = SubmissionDays(directory)
    try:
        LINK_ROOT.mkdir(parents=True, exist_ok=True)
        # Arr health checks expect category folders before the first grab.
        for category in CATEGORIES:
            with staging_category(category, create=True):
                pass
    except OSError:
        sys.exit("Bridge staging unavailable")
    try:
        store.recover()
        Bridge.store = store
    except (OSError, ValueError, TypeError, KeyError, AttributeError, RecursionError):
        sys.exit("Bridge torrent state unavailable")
    Bridge.usenet = Usenet.from_env(directory)
    Bridge.submissions.restored()
    try:
        Bridge.password = (KEY_DIR / "cloud-bridge-password").read_text().strip()
    except (OSError, ValueError):
        sys.exit("Bridge password unavailable")
    if not Bridge.password:
        sys.exit("Empty bridge password file")
    try:
        server = BridgeServer(("0.0.0.0", port), Bridge)
    except (OSError, OverflowError):
        sys.exit("Bridge listener unavailable")
    return server


if __name__ == "__main__":
    main(sys.argv[1:])
