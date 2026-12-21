#!/usr/bin/env python3
"""Exercise real Arr grabs and completed imports against a synthetic Flodni."""

import argparse
import contextlib
import hashlib
import json
import os
import re
import secrets
import sqlite3
import subprocess
import tempfile
import time
from collections import Counter, defaultdict
from pathlib import Path
from xml.etree import ElementTree as XML

if __package__:
    from .upstream import nzb, torrent_info
else:
    from upstream import nzb, torrent_info

BRIDGE = Path(__file__).resolve().parents[1]


def fixture_python_image():
    dockerfile = (BRIDGE / "Dockerfile").read_text(encoding="utf-8")
    images = re.findall(r"^ARG[ \t]+PYTHON_IMAGE=([^\r\n]*)$", dockerfile, re.MULTILINE)
    if len(images) != 1 or not re.fullmatch(
        r"python:[0-9]+\.[0-9]+\.[0-9]+-slim-[a-z0-9-]+@sha256:[0-9a-f]{64}",
        images[0],
    ):
        raise RuntimeError(
            "Bridge Dockerfile must pin its Python slim image by tag and digest"
        )
    return images[0]


PYTHON = fixture_python_image()
DEFAULT_APPS = {
    "sonarr": (
        "lscr.io/linuxserver/sonarr@sha256:b1741c12b620ed9345bafd5b0266c28ac8c44b46a3ee8548ab0f15c501d54156",
        8989,
        "4.0.20.3014",
    ),
    "radarr": (
        "lscr.io/linuxserver/radarr@sha256:07d984c203ea7f124d7382cf8155b3a84737f2d7877447259c9d20b69702d994",
        7878,
        "7.0.3.10918",
    ),
}
APPS = {
    name: (
        os.environ.get(f"FLODNI_TEST_{name.upper()}_IMAGE", digest),
        port,
        os.environ.get(f"FLODNI_TEST_{name.upper()}_VERSION", version),
    )
    for name, (digest, port, version) in DEFAULT_APPS.items()
}
STAGING = "/media/cloud-downloads"
VIRTUAL = "/cloud/virtual"
SERIES = "Synthetic Series"
MOVIE = "Synthetic Film"
ARR_UID = os.getuid() or 1000
ARR_GID = os.getgid() or 1000
CLIENT_JOBS = (
    "client_imported_jobs",
    "client_failed_jobs",
    "client_unknown_jobs",
    "client_partial_jobs",
    "client_mixed_jobs",
    "client_unavailable_jobs",
)
CLIENT_FIELDS = CLIENT_JOBS + (
    "client_overflow_jobs",
    "client_grabbed_rows",
    "client_imported_rows",
    "client_failed_rows",
)


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def fresh_header_samples(lines, app, count):
    # The fixture holds only the final physical video. Earlier successful
    # headers expire with each unavailable result and must be sampled again.
    prefix = f"{app} header "
    events = [line for line in lines if line.startswith(prefix)]
    return events[-(count + 1) :] == [
        f"{prefix}{count} unavailable",
        *(f"{prefix}{index} sampled" for index in range(1, count + 1)),
    ]


def count_differences(expected, observed):
    # Never include arbitrary snapshot keys or values in a failure report.
    differences = []
    for app in DEFAULT_APPS:
        for suffix in ("cloud", "usenet"):
            category = f"{app}-{suffix}"
            for field in CLIENT_FIELDS:
                want = expected.get(category, {}).get(field, 0)
                got = observed.get(category, {}).get(field, 0)
                if type(want) is int and type(got) is int and want != got:
                    differences.append(
                        f"{category} {field} expected {want} observed {got}"
                    )
    return ", ".join(differences)


def wait(description, predicate, timeout=60):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if result := predicate():
            return result
        time.sleep(1)
    raise RuntimeError(f"timed out waiting for {description}")


def run_command(command, operation, *, timeout, body=None, check=True):
    try:
        result = subprocess.run(
            command,
            input=body,
            capture_output=True,
            text=True,
            timeout=timeout,
            check=False,
        )
    except subprocess.TimeoutExpired:
        raise RuntimeError(f"{operation} timed out after {timeout} seconds") from None
    except OSError:
        raise RuntimeError(f"could not start {operation}") from None
    if check and result.returncode:
        raise RuntimeError(f"{operation} failed with exit status {result.returncode}")
    return result


def docker(*args, body=None, check=True):
    timeout = {"build": 600, "create": 120, "start": 120}.get(args[0], 60)
    return run_command(
        ["docker", *args],
        f"docker {args[0]}",
        timeout=timeout,
        body=body,
        check=check,
    )


def mount(source, destination, readonly=False):
    return (
        "--mount",
        f"type=bind,src={source},dst={destination}" + (",readonly" if readonly else ""),
    )


def configure_fields(schema, **values):
    for field in schema["fields"]:
        if field["name"] in values:
            field["value"] = values[field["name"]]
    return schema


def add_row(db, table, **fields):
    names = ", ".join(fields)
    placeholders = ", ".join("?" for _ in fields)
    db.execute(
        f"INSERT INTO {table} ({names}) VALUES ({placeholders})", tuple(fields.values())
    )


def seed_app(name, config):
    # The images create their actual versioned SQLite schemas first. Insert only
    # local metadata the applications would otherwise fetch from public sites.
    now = time.strftime("%Y-%m-%d %H:%M:%S", time.gmtime())
    with contextlib.closing(sqlite3.connect(config / f"{name}.db")) as db, db:
        db.execute("UPDATE QualityProfiles SET UpgradeAllowed=1, Cutoff=19 WHERE Id=1")
        add_row(db, "RootFolders", Path="/library")
        if name == "sonarr":
            add_row(
                db,
                "Series",
                Id=1,
                TvdbId=900001,
                TvRageId=0,
                TmdbId=0,
                TvMazeId=0,
                Title=SERIES,
                SortTitle=SERIES,
                TitleSlug="synthetic-series",
                CleanTitle="syntheticseries",
                Status=1,
                Images="[]",
                Path=f"/library/{SERIES}",
                Monitored=1,
                SeasonFolder=1,
                Runtime=22,
                SeriesType=0,
                UseSceneNumbering=0,
                FirstAired="2020-01-01",
                LastInfoSync=now,
                Year=2020,
                Seasons='[{"seasonNumber":1,"monitored":true}]',
                Genres="[]",
                Actors="[]",
                OriginalLanguage=1,
                QualityProfileId=1,
                Tags="[]",
                Added=now,
            )
            for episode in range(1, 4):
                add_row(
                    db,
                    "Episodes",
                    Id=episode,
                    SeriesId=1,
                    SeasonNumber=1,
                    EpisodeNumber=episode,
                    Title=f"Synthetic Episode {episode}",
                    EpisodeFileId=0,
                    Monitored=1,
                    Runtime=22,
                    UnverifiedSceneNumbering=0,
                    AirDate="2020-01-01",
                    AirDateUtc="2020-01-01 12:00:00",
                    TvdbId=900010 + episode,
                    Images="[]",
                )
        else:
            add_row(
                db,
                "MovieMetadata",
                Id=1,
                TmdbId=900002,
                Images="[]",
                Genres="[]",
                Title=MOVIE,
                SortTitle=MOVIE,
                CleanTitle="syntheticfilm",
                OriginalTitle=MOVIE,
                CleanOriginalTitle="syntheticfilm",
                OriginalLanguage=1,
                Status=1,
                Year=2020,
                Runtime=22,
                Recommendations="[]",
                InCinemas="2020-01-01",
                PhysicalRelease="2020-02-01",
                DigitalRelease="2020-02-01",
                LastInfoSync=now,
            )
            add_row(
                db,
                "Movies",
                Id=1,
                Path=f"/library/{MOVIE} (2020)",
                Monitored=1,
                QualityProfileId=1,
                Added=now,
                Tags="[]",
                MovieFileId=0,
                MinimumAvailability=0,
                MovieMetadataId=1,
            )


class Arr:
    def __init__(self, namespace, name, config):
        self.container = f"{namespace}-{name}"
        self.name = name
        self.config = config
        self.image, self.port, self.version = APPS[name]

    def api(self, path, body=None, method=None, allow_unavailable=False):
        script = r"""key=$(sed -n 's|.*<ApiKey>\([^<]*\)</ApiKey>.*|\1|p' /config/config.xml)
[ -n "$key" ] || exit 1
if [ "$3" = GET ]; then
    curl -sS --max-time 10 -w '\n%{http_code}' -H "X-Api-Key: $key" "http://127.0.0.1:$1/api/v3/$2"
else
    curl -sS --max-time 45 -w '\n%{http_code}' -H "X-Api-Key: $key" \
      -H 'Content-Type: application/json' --request "$3" --data-binary @- "http://127.0.0.1:$1/api/v3/$2"
fi"""
        verb = method or ("GET" if body is None else "POST")
        operation = f"{self.name} {verb} /api/v3/{path.partition('?')[0]}"
        reply = docker(
            "exec",
            "-i",
            self.container,
            "sh",
            "-c",
            script,
            "_",
            str(self.port),
            path,
            verb,
            body=None if body is None else json.dumps(body),
            check=False,
        )
        if reply.returncode and allow_unavailable:
            return None
        if reply.returncode:
            raise RuntimeError(f"{operation} did not return an HTTP response")
        content, _, status = reply.stdout.rpartition("\n")
        if not re.fullmatch(r"[1-5][0-9]{2}", status):
            raise RuntimeError(f"{operation} returned an invalid HTTP status")
        if not status.startswith("2"):
            if allow_unavailable:
                return None
            raise RuntimeError(f"{operation}: HTTP {status}")
        try:
            return json.loads(content) if content else None
        except json.JSONDecodeError:
            raise RuntimeError(
                f"{operation} returned an invalid JSON response"
            ) from None

    def ready(self):
        value = wait(
            f"{self.name} API",
            lambda: self.api("system/status", allow_unavailable=True),
            timeout=180,
        )
        if value["version"] != self.version:
            raise RuntimeError(f"unexpected {self.name} version")
        return value

    def api_key(self):
        return XML.parse(self.config / "config.xml").getroot().findtext("ApiKey")

    def configure(self, password, sab_key, select_release):
        config = self.api("config/mediamanagement")
        config.update(
            useScriptImport=True, scriptImportPath="/usr/local/bin/cloud-import"
        )
        self.api(f"config/mediamanagement/{config['id']}", config, "PUT")
        clients = self.api("downloadclient/schema")
        for protocol, code in (("QBittorrent", "cloud"), ("Sabnzbd", "usenet")):
            schema = next(
                x
                for x in clients
                if x["implementation"].casefold() == protocol.casefold()
            )
            schema.update(
                name=f"Synthetic {protocol}",
                enable=True,
                removeCompletedDownloads=True,
                removeFailedDownloads=True,
            )
            category = f"{self.name}-{code}"
            configure_fields(
                schema,
                host="bridge",
                port=8080,
                useSsl=False,
                username="integration" if code == "cloud" else "",
                password=password if code == "cloud" else "",
                apiKey=sab_key if code == "usenet" else "",
                category=category,
                movieCategory=category,
                tvCategory=category,
                recentTvPriority=0,
                olderTvPriority=0,
            )
            self.api("downloadclient/test", schema)
            self.api("downloadclient", schema)
        indexers = self.api("indexer/schema")
        for protocol, code in (("Torznab", "torrent"), ("Newznab", "nzb")):
            schema = next(x for x in indexers if x["implementation"] == protocol)
            schema.update(name=f"Synthetic {protocol}", enableInteractiveSearch=True)
            category = 5040 if self.name == "sonarr" else 2040
            configure_fields(
                schema, baseUrl=f"http://upstream:9080/{code}", categories=[category]
            )
            select_release(
                {
                    "key": "indexer-check",
                    "app": self.name,
                    "protocol": code,
                    "title": "Synthetic.Series.S01E01.720p.WEB-DL-GROUP"
                    if self.name == "sonarr"
                    else "Synthetic.Film.2020.720p.WEB-DL-GROUP",
                }
            )
            self.api("indexer", schema)
        print(
            f"{self.name} {self.version}: qBittorrent and SAB connection checks passed",
            flush=True,
        )

    def grab(self, fixture, search):
        found = self.api(f"release?{search}")
        matches = [item for item in found if item["title"] == fixture["title"]]
        if len(matches) != 1:
            raise RuntimeError(
                f"{self.name} returned {len(matches)} matching releases for {fixture['key']}"
            )
        self.api("release", matches[0])

    def refresh_downloads(self, *, confirm=False):
        command = self.api("command", {"name": "RefreshMonitoredDownloads"})
        if confirm:
            wait(
                f"{self.name} download refresh",
                lambda: self.api(f"command/{command['id']}")["status"] == "completed",
            )

    def history_rows(self, release):
        history = self.api("history?pageSize=100")["records"]
        download_ids = {
            entry["downloadId"]
            for entry in history
            if entry["eventType"] == "grabbed" and entry["sourceTitle"] == release
        }
        require(len(download_ids) <= 1, "multiple downloads for one fixture")
        return [entry for entry in history if entry.get("downloadId") in download_ids]

    def history(self, release):
        return {entry["eventType"] for entry in self.history_rows(release)}


class Harness:
    def __init__(self, root, cleanup, *, enforce=False):
        self.enforce = enforce
        self.root = root
        self.cleanup = cleanup
        self.expected_history = defaultdict(Counter)
        self.name = "flodni-integration-" + secrets.token_hex(4)
        self.image = "flodni-bridge:" + self.name
        self.fixtures = root / "fixtures"
        self.staging = root / "staging"
        self.media = root / "virtual"
        self.libraries = root / "libraries"
        self.secret_dir = root / "secrets"
        for directory in (
            self.fixtures,
            self.staging,
            self.media,
            self.libraries,
            self.secret_dir,
        ):
            directory.mkdir()
            directory.chmod(0o777)
        self.password = secrets.token_hex(16)
        self.sab_key = secrets.token_hex(16)
        self.token = secrets.token_hex(16)

    @staticmethod
    def write(path, value):
        path.write_text(value + "\n")
        path.chmod(0o444)

    def start(self, service, *options, alias=None):
        name = f"{self.name}-{service}"
        arguments = [
            "create",
            "--pull=never",
            "--name",
            name,
            "--network",
            self.name,
            "--dns=127.0.0.1",
        ]
        if alias:
            arguments.extend(("--network-alias", alias))
        docker(*arguments, *options)
        self.cleanup.callback(docker, "rm", "-f", name)
        docker("start", name)

    def setup(self):
        for name, (image, _, _) in APPS.items():
            if not re.fullmatch(
                rf"lscr\.io/linuxserver/{name}@sha256:[0-9a-f]{{64}}", image
            ):
                raise ValueError(f"{name} must use a pinned LinuxServer image digest")
        for image in (PYTHON, *(spec[0] for spec in APPS.values())):
            if docker("image", "inspect", image, check=False).returncode:
                raise RuntimeError(f"required cached image is absent: {image}")
        docker("build", "--pull=false", "--network=none", "-t", self.image, str(BRIDGE))
        self.cleanup.callback(docker, "image", "rm", self.image)
        docker("network", "create", "--internal", self.name)
        self.cleanup.callback(docker, "network", "rm", self.name)
        internal = docker("network", "inspect", "-f", "{{.Internal}}", self.name).stdout
        require(internal.strip() == "true", "fixture network is externally routed")
        for directory in (self.fixtures, self.secret_dir):
            self.write(directory / "flodni-token", self.token)
        self.write(self.secret_dir / "cloud-bridge-password", self.password)
        self.write(self.secret_dir / "cloud-bridge-usenet-key", self.sab_key)
        self.release({})
        upstream = Path(__file__).with_name("upstream.py")
        self.start(
            "upstream",
            *mount(self.fixtures, "/fixtures", True),
            *mount(upstream, "/upstream.py", True),
            PYTHON,
            "python3",
            "-B",
            "/upstream.py",
            alias="upstream",
        )
        # Gate the transfer itself so automatic refreshes cannot race staging.
        # The clients timestamp imports in whole seconds after the helper runs.
        wrapper = self.root / "fixture-import"
        wrapper.write_text(
            f"""#!/bin/sh
set -e
case "$1" in
    {STAGING}/radarr-cloud/*/*|{STAGING}/sonarr-cloud/*/*) sleep 1 ;;
esac
exec /usr/local/bin/cloud-import-real "$@"
"""
        )
        wrapper.chmod(0o555)
        apps = {}
        for name in APPS:
            config = self.root / name
            config.mkdir()
            config.chmod(0o777)
            library = self.libraries / name
            library.mkdir()
            library.chmod(0o777)
            app = apps[name] = Arr(self.name, name, config)
            self.start(
                name,
                "-e",
                f"PUID={ARR_UID}",
                "-e",
                f"PGID={ARR_GID}",
                *mount(config, "/config"),
                *mount(library, "/library"),
                *mount(self.media, VIRTUAL, True),
                *mount(self.staging, STAGING),
                *mount(wrapper, "/usr/local/bin/cloud-import", True),
                *mount(
                    BRIDGE / "cloud-import", "/usr/local/bin/cloud-import-real", True
                ),
                app.image,
                alias=name,
            )
        for name, app in apps.items():
            app.ready()
            self.write(self.secret_dir / f"{name}-key", app.api_key())
            docker("stop", app.container)
            seed_app(name, app.config)
            docker("start", app.container)
            app.ready()
        self.start(
            "bridge",
            "--read-only",
            "--cap-drop=ALL",
            "--security-opt=no-new-privileges",
            "--user",
            f"{ARR_UID}:{ARR_GID}",
            "--tmpfs",
            f"/state:uid={ARR_UID},gid={ARR_GID},mode=0700",
            *mount(self.secret_dir, "/run/secrets", True),
            *mount(self.staging, STAGING),
            "-e",
            "FLODNI_URL=http://upstream:9080",
            "-e",
            "BRIDGE_CLIENT_HISTORY=1",
            *(["-e", "BRIDGE_TORRENT_READINESS=enforce"] if self.enforce else []),
            "-e",
            "FLODNI_USENET_ENABLED=1",
            "-e",
            "FLODNI_USENET_CONNECTIONS=4",
            "-e",
            "FLODNI_USENET_CATALOG_QUOTA_BYTES=128",
            self.image,
            alias="bridge",
        )
        wait(
            "bridge SAB readiness",
            lambda: (
                docker(
                    "exec",
                    f"{self.name}-bridge",
                    "python3",
                    "-B",
                    "/app/flodni_bridge.py",
                    "--check-usenet",
                    check=False,
                ).returncode
                == 0
            ),
        )
        for app in apps.values():
            app.configure(self.password, self.sab_key, self.release)
        return apps

    def release(self, fixture):
        temporary = self.fixtures / ".release.tmp"
        temporary.write_text(json.dumps(fixture))
        temporary.replace(self.fixtures / "release.json")

    def video(self, key, color):
        output = self.root / f"{key}.mkv"
        run_command(
            [
                "ffmpeg",
                "-v",
                "error",
                "-f",
                "lavfi",
                "-i",
                f"color={color}:size=64x64:rate=1",
                "-f",
                "lavfi",
                "-i",
                "anullsrc=r=8000:cl=stereo",
                "-t",
                "1320",
                # PCM puts the generated file above Core's video size floor.
                "-c:a",
                *(["pcm_s16le"] if self.enforce else ["aac", "-b:a", "16k"]),
                "-c:v",
                "libx264",
                "-pix_fmt",
                "yuv420p",
                str(output),
            ],
            "FFmpeg fixture generation",
            timeout=90,
        )
        return output

    def stage_release(
        self, key, app, protocol, title, names, color, reject=False, episodes=()
    ):
        fixture = {
            "key": key,
            "app": app,
            "protocol": protocol,
            "title": title,
            "reject": reject,
        }
        if protocol == "nzb":
            prefix = "usenet/" + hashlib.sha256(nzb(fixture)).hexdigest()
        else:
            directory = "tv" if app == "sonarr" else "movies"
            prefix = f"{directory}/{key}"
        fixture["files"] = []
        if not reject:
            video = self.video(key, color)
            if self.enforce and protocol == "torrent":
                fixture["hold"] = True
            if episodes or "hold" in fixture:
                # The engine's sorted file index differs from metainfo order.
                fixture["source_files"] = [
                    (name, video.stat().st_size) for name in reversed(names)
                ]
                info_hash = hashlib.sha1(torrent_info(fixture)).hexdigest()
            if episodes:
                season_dir = "tv/Synthetic_Series (2020)/Season.01"
                fixture["file_metadata"] = {}
                for index, episode in enumerate(episodes, 1):
                    name = f"Synthetic_Series_S01E{episode:02d}_{info_hash[:8]}.mkv"
                    path = f"{season_dir}/{name}"
                    fixture["file_metadata"][path] = {
                        "path": f"/stubs/{path}",
                        "season": 1,
                        "episode": episode,
                        "file_index": index,
                    }
                prefix = season_dir
                names = [Path(path).name for path in fixture["file_metadata"]]
            elif "hold" in fixture:
                prefix = "movies"
                name = f"Synthetic_Film_2020_1080p_{info_hash[-8:]}.mkv"
                names = [name]
                path = f"{prefix}/{name}"
                fixture["file_metadata"] = {
                    path: {"path": f"/stubs/{path}", "file_index": 1}
                }
            for name in names:
                path = self.media / prefix / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.hardlink_to(video)
                fixture["files"].append((f"{prefix}/{name}", path.stat().st_size))
        self.release(fixture)
        return fixture

    def library_files(self, app):
        paths = (self.libraries / app).rglob("*.mkv")
        return {p for p in paths if p.is_file() or p.is_symlink()}

    def cleaned(self, app, protocol):
        app.refresh_downloads()
        category = f"{app.name}-{'cloud' if protocol == 'torrent' else 'usenet'}"
        journal = "torrents.json" if protocol == "torrent" else "usenet.json"
        result = docker(
            "exec",
            f"{self.name}-bridge",
            "python3",
            "-c",
            "import json, pathlib, sys; "
            "path = pathlib.Path('/state', sys.argv[1]); "
            "jobs = json.loads(path.read_text()) if path.exists() else {}; "
            "print(sum(job['category'] == sys.argv[2] for job in jobs.values()))",
            journal,
            category,
        )
        return result.stdout.strip() == "0" and not any(
            (self.staging / category).iterdir()
        )

    def fillers(self, action):
        # These synthetic hashes have no grab history, keeping workers busy
        # without sending anything to a tracker or to the Flodni fixture.
        script = Path(__file__).with_name("filing_load.py").read_text()
        docker("exec", "-i", f"{self.name}-bridge", "python3", "-", action, body=script)

    def verify_saturation(self, app, fixture, search):
        def refusals():
            logs = docker("logs", f"{self.name}-bridge").stdout
            return logs.count("Torrent filing capacity exhausted")

        before = refusals()
        try:
            app.grab(fixture, search)
        except RuntimeError as err:
            if not str(err).startswith(f"{app.name} POST /api/v3/release: HTTP "):
                raise
            print(f"{app.name}: saturated grab returned {err}", flush=True)
        else:
            raise RuntimeError(f"{app.name} accepted a saturated grab")
        require(refusals() > before, "grab did not reach saturated Bridge")
        require(
            all(
                row.get("sourceTitle") != fixture["title"]
                for row in app.api("history?pageSize=100")["records"]
            ),
            "saturation created release history",
        )
        self.check_blocklist(app, fixture)
        print(
            f"{app.name}: no grab history or blocklist entry after saturation",
            flush=True,
        )

    @staticmethod
    def check_blocklist(app, fixture):
        require(
            all(
                row["sourceTitle"] != fixture["title"]
                for row in app.api("blocklist?pageSize=100")["records"]
            ),
            "application blocklisted the release",
        )

    def client_counts(self):
        result = docker(
            "exec",
            f"{self.name}-bridge",
            "python3",
            "-B",
            "/app/flodni_bridge.py",
            "--stats",
        )
        snapshot = json.loads(result.stdout)
        require(snapshot["status"] == "ok", "Bridge statistics unavailable")
        # A run can span UTC midnight. Ignore submission and polling counters.
        totals = defaultdict(Counter)
        for day in snapshot["days"].values():
            for category, counts in day.items():
                for field, value in counts.items():
                    if field.startswith("client_"):
                        totals[category][field] += value
        return totals

    def verify_history(self, app, fixture, targets):
        rows = app.history_rows(fixture["title"])
        target = "episodeId" if app.name == "sonarr" else "movieId"
        terminal = "downloadFailed" if fixture["reject"] else "downloadFolderImported"
        grabs = [row[target] for row in rows if row["eventType"] == "grabbed"]
        results = [row[target] for row in rows if row["eventType"] == terminal]
        require(
            len(set(grabs)) == len(grabs) == targets
            and sorted(results) == sorted(grabs)
            and all(row["eventType"] in ("grabbed", terminal) for row in rows),
            f"{app.name}: expected one grab and one result per target",
        )
        suffix = "cloud" if fixture["protocol"] == "torrent" else "usenet"
        category = f"{app.name}-{suffix}"
        outcome = "failed" if fixture["reject"] else "imported"
        self.expected_history[category].update(
            {
                f"client_{outcome}_jobs": 1,
                "client_grabbed_rows": len(grabs),
                f"client_{outcome}_rows": len(results),
            }
        )

        def settled():
            counts = self.client_counts()
            # Overflow is already included in unavailable. Count each job once.
            observed = counts.get(category, Counter())
            jobs = sum(observed[field] for field in CLIENT_JOBS)
            expected = self.expected_history[category]
            if jobs < expected["client_imported_jobs"] + expected["client_failed_jobs"]:
                return False
            # Also catch unexpected outcomes or rows from saturation fillers.
            if counts != self.expected_history:
                details = count_differences(self.expected_history, counts)
                raise RuntimeError(f"{category}: incorrect client counts. {details}")
            return True

        wait(f"{category} Bridge client history counts", settled)
        print(f"{category}: one {outcome} job for {targets} targets", flush=True)

    @staticmethod
    def queued(app, fixture, digest, targets):
        history = app.history_rows(fixture["title"])
        require(
            len(history) <= targets
            and all(
                row["downloadId"].lower() == digest and row["eventType"] == "grabbed"
                for row in history
            ),
            "held job was grabbed again, imported or failed",
        )
        records = app.api("queue?pageSize=100")["records"]
        rows = [
            row for row in records if (row.get("downloadId") or "").lower() == digest
        ]
        require(
            all(
                row["status"] in ("queued", "downloading", "paused")
                and row.get("trackedDownloadState") == "downloading"
                for row in rows
            ),
            "held torrent is no longer pending in the application",
        )
        size = sum(length for _, length in fixture["files"])
        return (
            len(rows) == len(history) == targets
            and size > 0
            and all(
                row["status"] == "queued"
                and row.get("size") == row.get("sizeleft") == size
                for row in rows
            )
        )

    def verify_hold(self, app, fixture, targets, before):
        digest = hashlib.sha1(torrent_info(fixture)).hexdigest()
        marker = f"{app.name} header {len(fixture['files'])} unavailable"
        wait(
            f"{app.name} simulated unavailable header",
            lambda: (
                marker in docker("logs", f"{self.name}-upstream").stdout.splitlines()
            ),
        )

        # A cached pre-filing queue row cannot prove that the client accepts
        # checkingDL. Wait for a refresh started after the simulated refusal.
        def refreshed():
            app.refresh_downloads(confirm=True)
            return self.queued(app, fixture, digest, targets)

        wait(f"{app.name} queued download with all selected bytes remaining", refreshed)
        script = Path(__file__).with_name("filing_load.py").read_text()
        docker(
            "exec",
            "-i",
            f"{self.name}-bridge",
            "python3",
            "-",
            "held",
            digest,
            str(sum(size for _, size in fixture["files"])),
            body=script,
        )
        category = self.staging / f"{app.name}-cloud"
        require(
            (not category.exists() or not any(category.iterdir()))
            and {path: path.readlink() for path in self.library_files(app.name)}
            == before,
            "unavailable header exposed staging or changed the library",
        )
        self.check_blocklist(app, fixture)
        self.release(fixture | {"hold": False})
        print(
            f"{app.name}: held in queue without staging, allowing header recovery",
            flush=True,
        )

    def verify_import(self, app, fixture, search, *, targets=1):
        before = None
        if fixture.get("hold"):
            before = {path: path.readlink() for path in self.library_files(app.name)}
        app.grab(fixture, search)
        if before is not None:
            self.verify_hold(app, fixture, targets, before)
        expected = {VIRTUAL + "/" + path for path, _ in fixture["files"]}

        def imported():
            app.refresh_downloads()
            if "downloadFolderImported" not in app.history(fixture["title"]):
                return False
            links = self.library_files(app.name)
            targets = {str(path.readlink()) for path in links if path.is_symlink()}
            return (
                links if expected == targets and len(links) == len(expected) else False
            )

        files = wait(
            f"{app.name} completed import of {fixture['key']}",
            imported,
            timeout=90,
        )
        if fixture["protocol"] == "torrent":
            self.check_blocklist(app, fixture)
        if fixture.get("hold"):
            logs = docker("logs", f"{self.name}-upstream").stdout.splitlines()
            require(
                fresh_header_samples(logs, app.name, len(fixture["files"])),
                "import without a fresh ordered sample of every physical video",
            )
        for path in files:
            require(path.is_symlink(), "Arr did not install a library symlink")
            target = str(path.readlink()).removeprefix(VIRTUAL + "/")
            require((self.media / target).is_file(), "missing fixture link target")
            # Verify through the application's own bind namespace, not host symlink resolution.
            relative = path.relative_to(self.libraries / app.name)
            value = docker(
                "exec",
                "--user",
                f"{ARR_UID}:{ARR_GID}",
                app.container,
                "sha256sum",
                f"/library/{relative}",
            ).stdout.split()[0]
            require(
                value == hashlib.sha256((self.media / target).read_bytes()).hexdigest(),
                "imported link did not return the expected media bytes",
            )
        wait(
            f"{app.name} completed staging cleanup for {fixture['key']}",
            lambda: self.cleaned(app, fixture["protocol"]),
        )
        self.verify_history(app, fixture, targets)
        print(f"{app.name}: {fixture['key']} imported and staging cleaned", flush=True)
        return files

    def verify_rejection(self, app, fixture, search, *, targets=1):
        before = {path: path.readlink() for path in self.library_files(app.name)}
        app.grab(fixture, search)

        def failed():
            return self.cleaned(app, fixture["protocol"]) and (
                "downloadFailed" in app.history(fixture["title"])
            )

        wait(f"{app.name} failed candidate history and cleanup", failed)
        require(
            {path: path.readlink() for path in self.library_files(app.name)} == before,
            "failed replacement changed existing library links",
        )
        self.verify_history(app, fixture, targets)
        print(
            f"{app.name}: higher-quality rejection retained existing links", flush=True
        )

    def run(self):
        apps = self.setup()
        radarr = apps["radarr"]
        sonarr = apps["sonarr"]
        multi = self.stage_release(
            "episode-pair",
            "sonarr",
            "nzb",
            "Synthetic.Series.S01E01E02.720p.WEB-DL-GROUP",
            ["Synthetic.Series.S01E01E02.720p.WEB-DL-GROUP.mkv"],
            "blue",
        )
        self.verify_import(sonarr, multi, "episodeId=1", targets=2)
        episodes = sonarr.api("episode?seriesId=1")
        files = {
            episode["episodeNumber"]: episode["episodeFileId"] for episode in episodes
        }
        require(
            files[1] == files[2] != 0 and files[3] == 0,
            "episodes did not share the multi-episode file",
        )
        first = self.stage_release(
            "movie-torrent",
            "radarr",
            "torrent",
            "Synthetic.Film.2020.720p.WEB-DL-GROUP",
            ["Synthetic.Film.2020.720p.WEB-DL-GROUP.mkv"],
            "black",
        )
        if not self.enforce:
            self.fillers("add")
            self.verify_saturation(radarr, first, "movieId=1")
        pack = self.stage_release(
            "season-pack",
            "sonarr",
            "torrent",
            "Synthetic.Series.S01.1080p.BluRay-GROUP",
            [
                "Synthetic.Series.S01E01E02.1080p.BluRay-GROUP.mkv",
                "Synthetic.Series.S01E03.1080p.BluRay-GROUP.mkv",
            ],
            "white",
            episodes=(1, 3),
        )
        if not self.enforce:
            self.verify_saturation(sonarr, pack, "seriesId=1&seasonNumber=1")
            self.fillers("remove")
        self.verify_import(sonarr, pack, "seriesId=1&seasonNumber=1", targets=3)
        episodes = sonarr.api("episode?seriesId=1")
        packed_files = {
            episode["episodeNumber"]: episode["episodeFileId"] for episode in episodes
        }
        # Sonarr protects multi-episode files from replacement by subset files.
        require(
            packed_files[1] == packed_files[2] != 0
            and packed_files[3] not in (0, packed_files[1])
            and packed_files[1] != files[1],
            "season pack did not replace the pair and fill three episodes",
        )
        print(
            "sonarr: multi-episode import replaced by three season-pack episodes",
            flush=True,
        )
        if self.enforce:
            self.release(first)
            self.verify_import(radarr, first, "movieId=1")
            return
        rejection = self.stage_release(
            "episode-rejection",
            "sonarr",
            "nzb",
            "Synthetic.Series.S01.2160p.BluRay-GROUP",
            [],
            "black",
            reject=True,
        )
        self.verify_rejection(sonarr, rejection, "seriesId=1&seasonNumber=1", targets=3)

        self.release(first)
        previous = self.verify_import(radarr, first, "movieId=1")
        upgrade = self.stage_release(
            "movie-upgrade",
            "radarr",
            "nzb",
            "Synthetic.Film.2020.1080p.BluRay-GROUP",
            ["Synthetic.Film.2020.1080p.BluRay-GROUP.mkv"],
            "red",
        )
        current = self.verify_import(radarr, upgrade, "movieId=1")
        require(
            len(current) == 1 and previous.isdisjoint(current),
            "movie upgrade did not replace the file",
        )
        require(
            not any(path.is_symlink() for path in previous),
            "movie upgrade retained an old link",
        )
        rejection = self.stage_release(
            "movie-rejection",
            "radarr",
            "nzb",
            "Synthetic.Film.2020.2160p.BluRay-GROUP",
            [],
            "black",
            reject=True,
        )
        self.verify_rejection(radarr, rejection, "movieId=1")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--enforce",
        action="store_true",
        help="Hold and recover torrent imports against simulated Core headers",
    )
    args = parser.parse_args()
    with (
        tempfile.TemporaryDirectory(prefix="flodni-bridge-integration-") as directory,
        contextlib.ExitStack() as cleanup,
    ):
        Harness(Path(directory).resolve(), cleanup, enforce=args.enforce).run()
