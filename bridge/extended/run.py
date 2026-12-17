#!/usr/bin/env python3
"""Qualify Flodni Bridge in an isolated Linux namespace (Docker --network none)."""

import argparse
import contextlib
import hashlib
import http.client
import importlib.util
import json
import os
import random
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

SOURCE = Path(__file__).resolve().parents[1]
TOKEN = "fixture-flodni-token"
SAB_KEY = "a" * 32
PASSWORD = "fixture-bridge-password"
BOUNDARY = "bridge-extended-fixture"
TIMEOUT = 8


def wait_for(predicate, description):
    deadline = time.monotonic() + TIMEOUT
    while time.monotonic() < deadline:
        if result := predicate():
            return result
        time.sleep(0.02)
    raise AssertionError(f"timed out waiting for {description}")


def check(condition, reason):
    if not condition:
        raise AssertionError(reason)


def multipart(field, filename, data, **fields):
    prefix = b"".join(
        f'--{BOUNDARY}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n{value}\r\n'.encode()
        for name, value in fields.items()
    )
    return (
        prefix
        + f'--{BOUNDARY}\r\nContent-Disposition: form-data; name="{field}"; '
        f'filename="{filename}"\r\nContent-Type: application/octet-stream\r\n\r\n'.encode()
        + data
        + f"\r\n--{BOUNDARY}--\r\n".encode()
    )


def torrent(label):
    name = label.encode()
    info = (
        b"d6:lengthi1e4:name"
        + str(len(name)).encode()
        + b":"
        + name
        + b"12:piece lengthi16384e6:pieces20:"
        + b"\x00" * 20
        + b"7:privatei1ee"
    )
    return b"d4:info" + info + b"e", hashlib.sha1(info).hexdigest()


def nzb(label, size=0):
    return b"<nzb><head>" + label.encode() + b"x" * size + b"</head></nzb>"


class Upstreams:
    def __init__(self, root):
        self.root = root
        self.blocked = None
        self.torrent_pending = threading.Event()
        self.usenet_pending = threading.Event()
        self.release = threading.Event()

    def handler(self):
        fixture = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def answer(self, status, value):
                raw = json.dumps(value).encode()
                self.send_response(status)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                with contextlib.suppress(BrokenPipeError, ConnectionResetError):
                    self.wfile.write(raw)

            def do_GET(self):
                path = urllib.parse.urlsplit(self.path).path
                if path == "/api/library/nzb/status":
                    check(
                        self.headers.get("Authorization") == f"Bearer {TOKEN}",
                        "missing Flodni auth",
                    )
                    value = {
                        "enabled": True,
                        "ready": True,
                        "degraded": False,
                        "connections": 4,
                        "catalog": {
                            "limit_bytes": 1048576,
                            "releases": 0,
                            "invalid": 0,
                            "used_bytes": 0,
                        },
                    }
                else:
                    check(
                        self.headers.get("X-Api-Key") == "fixture-arr-key",
                        "missing Arr auth",
                    )
                    check(
                        not self.headers.get("Authorization"),
                        "Arr received the Flodni token",
                    )
                    value = (
                        {"records": [{"movieId": 1}]}
                        if path == "/api/v3/history"
                        else {"title": "Synthetic", "year": 2000}
                    )
                self.answer(200, value)

            def do_POST(self):
                check(
                    self.headers.get("Authorization") == f"Bearer {TOKEN}",
                    "missing Flodni auth",
                )
                raw = self.rfile.read(int(self.headers["Content-Length"]))
                if self.path == "/api/library/add":
                    data = json.loads(raw)
                    key = data["hash"]
                    if key == fixture.blocked:
                        fixture.torrent_pending.set()
                        fixture.release.wait(TIMEOUT)
                    status = 200
                    relative = f"movies/{key}/sample.mkv"
                    answer = {"files": [{"fuse_path": relative, "size": 1}]}
                else:
                    check(self.path == "/api/library/nzb", "unexpected upstream route")
                    if b"crash-fixture" in raw:
                        fixture.usenet_pending.set()
                        fixture.release.wait(TIMEOUT)
                    key = hashlib.sha256(raw).hexdigest()
                    status = 201
                    relative = f"usenet/{key}/sample.mkv"
                    answer = {"id": key, "files": [{"path": relative, "size": 1}]}
                target = fixture.root / relative
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(b"x")
                self.answer(status, answer)

        return Handler


class Fixture:
    def __init__(self, root, upstream, rss_mib):
        self.root = root
        self.upstream = upstream
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), upstream.handler())
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.process = None
        self.token = ""
        self.rss_limit = rss_mib * 1024
        self.peak_rss = 0
        self.state = root / "state"
        self.links = root / "links"
        self.state.mkdir()
        (self.state / "flodni-token").write_text(TOKEN)
        (self.state / "cloud-bridge-password").write_text(PASSWORD)
        (self.state / "cloud-bridge-usenet-key").write_text(SAB_KEY)
        (self.state / "radarr-key").write_text("fixture-arr-key")

    def start(self):
        with socket.socket() as chosen:
            chosen.bind(("127.0.0.1", 0))
            self.port = chosen.getsockname()[1]
        base = f"http://127.0.0.1:{self.server.server_port}"
        env = {
            "PATH": os.defpath,
            "PYTHONDONTWRITEBYTECODE": "1",
            "PORT": str(self.port),
            "STATE_DIR": str(self.state),
            "KEY_DIR": str(self.state),
            "FLODNI_TOKEN_FILE": str(self.state / "flodni-token"),
            "LINK_ROOT": str(self.links),
            "CLOUD_ROOT": str(self.upstream.root),
            "FLODNI_URL": base,
            "GOSTORM_URL": base,
            "RADARR_URL": base,
            "FLODNI_USENET_ENABLED": "1",
            "FLODNI_USENET_CONNECTIONS": "4",
            "FLODNI_USENET_CATALOG_QUOTA_BYTES": "1048576",
        }
        with (self.root / "bridge.log").open("ab") as report:
            self.process = subprocess.Popen(
                [sys.executable, str(SOURCE / "flodni_bridge.py")],
                env=env,
                stdout=report,
                stderr=subprocess.STDOUT,
            )

        def healthy():
            check(self.process.poll() is None, "bridge exited before becoming ready")
            try:
                return self.call("/health")[0] == 200
            except OSError:
                return False

        wait_for(healthy, "bridge heartbeat")
        status, body, headers = self.call(
            "/api/v2/auth/login", fields={"password": PASSWORD}
        )
        check((status, body) == (200, b"Ok."), "qBittorrent login failed")
        self.token = headers["Set-Cookie"].split(";", 1)[0]
        self.sample_rss()

    def stop(self, *, abruptly=False):
        if self.process is None:
            return
        if self.process.poll() is None:
            if abruptly:
                self.process.kill()
            else:
                self.process.terminate()
            try:
                self.process.wait(TIMEOUT)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait(TIMEOUT)
                raise
        self.process = None
        self.token = ""

    def close(self):
        self.upstream.release.set()
        try:
            self.stop()
        finally:
            self.server.shutdown()
            self.server.server_close()
            self.thread.join(TIMEOUT)

    def call(self, path, *, fields=None, body=None):
        headers = {"Cookie": self.token}
        if fields is not None:
            headers["Content-Type"] = "application/x-www-form-urlencoded"
            body = urllib.parse.urlencode(fields).encode()
        elif body is not None:
            headers["Content-Type"] = f"multipart/form-data; boundary={BOUNDARY}"
        with contextlib.closing(
            http.client.HTTPConnection("127.0.0.1", self.port, timeout=TIMEOUT)
        ) as conn:
            conn.request(
                "GET" if body is None else "POST", path, body=body, headers=headers
            )
            with conn.getresponse() as reply:
                return reply.status, reply.read(), dict(reply.getheaders())

    def torrent_add(self, data):
        status, body, _ = self.call(
            "/api/v2/torrents/add",
            body=multipart(
                "torrents", "synthetic.torrent", data, category="radarr-cloud"
            ),
        )
        check((status, body) == (200, b"Ok."), "torrent submission failed")

    def torrents(self):
        status, body, _ = self.call("/api/v2/torrents/info")
        check(status == 200, "torrent listing failed")
        return {row["hash"]: row for row in json.loads(body)}

    def torrent_remove(self, key):
        status, _, _ = self.call(
            "/api/v2/torrents/delete", fields={"hashes": key, "deleteFiles": "true"}
        )
        check(status == 200, "torrent removal failed")

    def sab(self, mode, body=None, **fields):
        query = urllib.parse.urlencode({"apikey": SAB_KEY, "mode": mode, **fields})
        status, raw, _ = self.call("/api?" + query, body=body)
        check(status == 200, f"SAB {mode} returned status {status}")
        return json.loads(raw)

    def usenet_add(self, data):
        answer = self.sab(
            "addfile",
            body=multipart("name", "synthetic.nzb", data),
            cat="sonarr-usenet",
        )
        (uid,) = answer["nzo_ids"]
        return uid

    def usenet_rows(self, mode):
        return {row["nzo_id"]: row for row in self.sab(mode)[mode]["slots"]}

    def sample_rss(self):
        proc = Path(f"/proc/{self.process.pid}/status")
        if proc.is_file():
            kib = next(
                int(line.split()[1])
                for line in proc.read_text().splitlines()
                if line.startswith("VmRSS:")
            )
        else:
            kib = int(
                subprocess.check_output(
                    ["ps", "-o", "rss=", "-p", str(self.process.pid)], text=True
                )
            )
        self.peak_rss = max(self.peak_rss, kib)
        check(
            self.peak_rss <= self.rss_limit,
            f"peak RSS {self.peak_rss} KiB exceeds budget",
        )
        return kib


def completed(fixture, mode, key):
    def probe():
        if mode == "torrent":
            row = fixture.torrents().get(key, {})
            return row.get("content_path") if row.get("state") == "stoppedUP" else None
        row = fixture.usenet_rows("history").get(key, {})
        return row.get("storage") if row.get("status") == "Completed" else None

    folder = Path(wait_for(probe, f"{mode} completion"))
    link = folder / "sample.mkv"
    check(
        link.is_symlink() and link.read_bytes() == b"x",
        "staging link cannot serve the fixture bytes",
    )
    return folder


def crash_and_recover(fixture):
    data, key = torrent("crash-fixture")
    fixture.upstream.blocked = key
    fixture.torrent_add(data)
    uid = fixture.usenet_add(nzb("crash-fixture"))
    check(
        fixture.upstream.torrent_pending.wait(TIMEOUT), "torrent never reached upstream"
    )
    check(fixture.upstream.usenet_pending.wait(TIMEOUT), "NZB never reached upstream")
    check(fixture.torrents()[key]["state"] == "metaDL", "pending torrent changed state")
    check(
        fixture.usenet_rows("queue")[uid]["status"] == "Queued",
        "pending NZB changed state",
    )
    fixture.stop(abruptly=True)
    fixture.upstream.blocked = None
    fixture.upstream.release.set()
    fixture.start()
    check(
        fixture.torrents()[key]["state"] == "error",
        "interrupted torrent did not recover",
    )
    check(
        fixture.usenet_rows("queue")[uid]["status"] == "Paused",
        "interrupted NZB was not held",
    )
    check(not fixture.usenet_rows("history"), "interrupted NZB was reported complete")
    check(
        not list((fixture.links / "radarr-cloud").iterdir()),
        "interrupted torrent left staging",
    )
    check(
        not list((fixture.links / "sonarr-usenet").iterdir()),
        "interrupted NZB left staging",
    )
    fixture.sab("queue", name="delete", value=uid)
    fixture.torrent_add(data)
    completed(fixture, "torrent", key)
    fixture.torrent_remove(key)
    retry = fixture.usenet_add(nzb("crash-fixture"))
    check(retry != uid, "NZB retry reused a removed job")
    completed(fixture, "usenet", retry)
    fixture.sab("history", name="delete", value=retry, del_files="1")


def legacy_upgrade(fixture):
    key, uid = "1" * 40, "2" * 32
    folder = fixture.links / "radarr-cloud" / "legacy-job"
    folder.mkdir(parents=True)
    file = folder / "sample.mkv"
    target = fixture.upstream.root / "movies" / "legacy" / file.name
    target.parent.mkdir(parents=True)
    target.write_bytes(b"x")
    file.symlink_to(target)
    (fixture.state / "torrents.json").write_text(
        json.dumps(
            {
                key: {
                    "hash": key,
                    "category": "radarr-cloud",
                    "name": "legacy-job",
                    "state": "stoppedUP",
                    "progress": 1,
                    "size": 1,
                    "added_on": 1,
                    "content_path": str(folder),
                    "files": [{"name": file.name, "size": 1}],
                }
            }
        )
    )
    (fixture.state / "usenet.json").write_text(
        json.dumps(
            {
                uid: {
                    "category": "sonarr-usenet",
                    "nzo_id": uid,
                    "name": "legacy-job",
                    "digest": "3" * 64,
                    "status": "Failed",
                    "bytes": 0,
                    "fail_message": "temporary Flodni or staging failure",
                }
            }
        )
    )
    fixture.start()
    check(completed(fixture, "torrent", key) == folder, "legacy torrent staging moved")
    check(
        fixture.usenet_rows("queue")[uid]["status"] == "Paused",
        "legacy Usenet hold lost",
    )
    fixture.torrent_remove(key)
    fixture.sab("queue", name="delete", value=uid)
    check(not folder.exists(), "legacy staging was not removed")


def soak(fixture, rng, cycles):
    torrents, usenet = {}, {}
    actions = (
        "add torrent",
        "add Usenet",
        "remove torrent",
        "remove Usenet",
        "restart",
    )
    for step in range(cycles):
        action = rng.choice(actions)
        if action == "add torrent":
            data, key = torrent(f"fixture-{step}")
            fixture.torrent_add(data)
            torrents[key] = completed(fixture, "torrent", key)
        elif action == "add Usenet":
            uid = fixture.usenet_add(nzb(f"fixture-{step}"))
            usenet[uid] = completed(fixture, "usenet", uid)
        elif action == "remove torrent" and torrents:
            key = rng.choice(list(torrents))
            fixture.torrent_remove(key)
            check(not torrents.pop(key).exists(), "torrent staging survived delete")
        elif action == "remove Usenet" and usenet:
            uid = rng.choice(list(usenet))
            fixture.sab("history", name="delete", value=uid, del_files="1")
            check(not usenet.pop(uid).exists(), "Usenet staging survived delete")
        elif action == "restart":
            fixture.stop()
            fixture.start()
        check(
            set(fixture.torrents()) == set(torrents),
            "torrent state diverged from fixture model",
        )
        check(
            set(fixture.usenet_rows("history")) == set(usenet),
            "Usenet state diverged from fixture model",
        )
        check(
            all(
                (folder / "sample.mkv").is_symlink()
                for folder in (*torrents.values(), *usenet.values())
            ),
            "active folder lost its link",
        )
        fixture.sample_rss()
    for key in torrents:
        fixture.torrent_remove(key)
    for uid in usenet:
        fixture.sab("history", name="delete", value=uid, del_files="1")
    for category in ("radarr-cloud", "sonarr-usenet"):
        check(
            not list((fixture.links / category).iterdir()),
            "staging files survived soak cleanup",
        )


def benchmark(fixture, large_mib):
    data = nzb("benchmark-fixture", large_mib * 1024 * 1024)
    start = time.perf_counter()
    uid = fixture.usenet_add(data)
    submit = time.perf_counter() - start
    sample = fixture.sample_rss()
    completed(fixture, "usenet", uid)
    total = time.perf_counter() - start
    fixture.sab("history", name="delete", value=uid, del_files="1")
    print(
        f"Large NZB {len(data)} bytes. Submit {submit:.3f}s. Complete {total:.3f}s. RSS {sample} KiB."
    )


def parser_fuzz(rng, cases):
    spec = importlib.util.spec_from_file_location(
        "bridge_fixture", SOURCE / "flodni_bridge.py"
    )
    bridge = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(bridge)
    for index in range(cases):
        data, key = torrent(f"generated-{index}-{rng.randrange(100_000)}")
        check(
            bridge.torrent_identity(data)[0] == key, "valid metainfo identity changed"
        )
        malformed = (
            data[: rng.randrange(len(data))] if index % 2 else data + rng.randbytes(1)
        )
        try:
            bridge.torrent_identity(malformed)
        except ValueError:
            pass
        else:
            raise AssertionError("truncated metainfo or trailing data was accepted")
        payload = rng.randbytes(rng.randrange(129))
        content_type = f"multipart/form-data; boundary={BOUNDARY}"
        body = multipart("name", "synthetic.nzb", payload)
        fields, files = bridge.parse_form(content_type, body, filenames=True)
        check(
            not fields and files == [("name", payload, "synthetic.nzb")],
            "multipart changed bytes",
        )
        fields, files = bridge.parse_form(
            content_type, rng.randbytes(rng.randrange(129)), filenames=True
        )
        check(not fields and not files, "unframed multipart was parsed as a file")


def isolated_docker():
    if sys.platform != "linux" or not Path("/.dockerenv").is_file():
        return False
    interfaces = Path("/sys/class/net")
    try:
        # Linux may create administratively down tunnel interfaces in every namespace.
        active = {
            name
            for _, name in socket.if_nameindex()
            if int((interfaces / name / "flags").read_text(), 16) & 1  # IFF_UP
        }
    except (OSError, ValueError):
        return False
    return active == {"lo"}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cycles", type=int, default=24)
    parser.add_argument("--fuzz-cases", type=int, default=64)
    parser.add_argument("--seed", type=int, default=20261217)
    parser.add_argument("--large-mib", type=int, choices=range(1, 16), default=4)
    parser.add_argument("--rss-mib", type=int, default=192)
    args = parser.parse_args()
    if (
        not 1 <= args.cycles <= 2000
        or not 1 <= args.fuzz_cases <= 10000
        or args.rss_mib <= 0
    ):
        parser.error("set positive bounded cycle, fuzz and RSS limits")
    if not isolated_docker():
        parser.error("run this suite in a Linux Docker container with --network none")
    parser_fuzz(random.Random(args.seed), args.fuzz_cases)
    with tempfile.TemporaryDirectory(prefix="flodni-bridge-extended-") as directory:
        root = Path(directory)
        fixture = Fixture(root, Upstreams(root / "virtual"), args.rss_mib)
        try:
            legacy_upgrade(fixture)
            crash_and_recover(fixture)
            soak(fixture, random.Random(args.seed), args.cycles)
            benchmark(fixture, args.large_mib)
            print(
                f"Passed legacy upgrade, abrupt restart, {args.cycles} lifecycle operations "
                f"and {args.fuzz_cases} parser cases with seed {args.seed}. "
                f"Peak sampled bridge RSS {fixture.peak_rss} KiB."
            )
        finally:
            fixture.close()


if __name__ == "__main__":
    main()
