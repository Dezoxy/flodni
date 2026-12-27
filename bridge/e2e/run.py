#!/usr/bin/env python3
"""Exercise the bridge, importer, and real FUSE reads on a disposable Docker network."""

import argparse
import json
import re
import secrets
import subprocess
import tempfile
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
STAGE = "/media/cloud-downloads"
READ_ONLY_STAGE = "/media/cloud-downloads-readonly"
MOUNT = "/mnt/flodni-virtual"
MOVIE = "radarr-cloud"
RELEASE = "Flodni.E2E.2026.1080p.WEB-DL"
NZB_CATEGORY = "radarr-usenet"
ARTICLE_SIZE = 256 * 1024
PAGE = 4096


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def command(*args, timeout=40, data=None, check=True):
    return subprocess.run(
        args, input=data, capture_output=True, timeout=timeout, check=check
    )


def docker(*args, **kwargs):
    return command("docker", *args, **kwargs).stdout


def wait_for(description, probe, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if result := probe():
            return result
        time.sleep(0.5)
    raise RuntimeError(f"Timed out waiting for {description}")


def fuse_mount_reason(tail, marker):
    reasons = {
        b"permission denied": "fuse_permission",
        b"operation not permitted": "fuse_permission",
        b"device or resource busy": "fuse_busy",
        b"no such file or directory": "fuse_missing",
        b"no such device": "fuse_missing",
        b"invalid argument": "fuse_invalid",
    }
    error = tail.rpartition(marker)[2].partition(b"\n")[0].lower()
    for message, reason in reasons.items():
        if message in error:
            return reason

    # The helper inherits stderr from go-fuse, which may report only its
    # exit status to Core. Docker captures the two streams separately.
    for line in reversed(tail.splitlines()):
        program, _, failure = line.partition(b": ")
        directory, _, binary = program.rpartition(b"/")
        if directory not in (b"", b"/usr/bin", b"/bin") or binary not in (
            b"fusermount3",
            b"fusermount",
        ):
            continue
        action, _, message = failure.rpartition(b": ")
        if action in (
            b"mount failed",
            b"failed to open /dev/fuse",
        ) or action.startswith(b"failed to access mountpoint "):
            return reasons.get(message.lower(), "fuse_mount")
    return "fuse_mount"


def core_exit_reason(container):
    # Core logs can include paths, credentials and provider data. Only fixed
    # startup errors from the entrypoint, daemon and engine may select a label.
    try:
        logs = command(
            "docker", "logs", "--tail", "100", container, check=False, timeout=5
        )
    except (OSError, subprocess.SubprocessError):
        return "logs_unavailable"
    if logs.returncode:
        return "logs_unavailable"
    tail = logs.stdout[-65536:] + b"\n" + logs.stderr[-65536:]
    for marker, category in (
        (b"Missing required config file at ", "config_missing"),
        (
            b"flodni: refusing to start: config file /config.json exists but cannot be read",
            "config_read",
        ),
        (
            b"flodni: refusing to start: config file /config.json does not parse",
            "config_parse",
        ),
        (b"flodni: refusing to start:", "config_invalid"),
        (b"[Auth] refusing to start: auth_tokens_file ", "auth_token_file"),
        (b"[Auth] refusing to start:", "auth"),
        (
            b"[Usenet] refusing to start: Usenet requires control API authentication",
            "usenet_auth",
        ),
        (
            b"[Usenet] refusing to start: cannot reserve usenet under the mount",
            "usenet_mount_conflict",
        ),
        (
            b"[Usenet] refusing to start: FLODNI_USENET_CONFIG and the Usenet catalog",
            "usenet_paths",
        ),
        (b"[Usenet] refusing to start:", "usenet"),
        (b"FUSE mount failed", "fuse_mount"),
        (b"is stale or unreadable.", "fuse_stale"),
        (b"Error open bboltDB:", "state_bbolt"),
        (b"Error open jsonDB", "state_json"),
        (b"already in use! Please set different port for HTTP.", "engine_port"),
        (b"BTS.Connect() error!", "engine_connect"),
        (b"panic: ", "panic"),
    ):
        if marker in tail:
            if category == "fuse_mount":
                return fuse_mount_reason(tail, marker)
            return category
    return "unexpected"


class Stack:
    certificate_days = 1
    labels = ()  # Optional ownership label for cleanup after a Docker CLI timeout.
    container_flags = ()  # Applies to services and one-shot helpers alike.

    def __init__(self, args, work):
        self.args = args
        self.work = work
        self.network = f"flodni-bridge-e2e-{secrets.token_hex(5)}"
        self.network_created = False
        self.containers = []
        self.volumes = []
        self.cookie = ""

    def name(self, role):
        return f"{self.network}-{role}"

    def execute(self, role, *args, **kwargs):
        return docker("exec", "-i", self.name(role), *args, **kwargs)

    def volume(self, name):
        volume = self.name(name)
        docker("volume", "create", volume)
        self.volumes.append(volume)
        return volume

    def start(self, role, image, flags, *args):
        container = self.name(role)
        docker(
            "create",
            "--pull=never",
            "--name",
            container,
            "--network",
            self.network,
            "--dns=127.0.0.1",
            "--network-alias",
            role,
            *self.container_flags,
            *flags,
            image,
            *args,
        )
        self.containers.append(container)
        docker("start", container)

    def close(self, *, failed):
        if failed:
            for name in self.containers:
                try:
                    state = (
                        docker(
                            "inspect",
                            "--format",
                            "{{.State.Status}} (exit {{.State.ExitCode}})",
                            name,
                            check=False,
                            timeout=5,
                        )
                        .decode()
                        .strip()
                    )
                except subprocess.TimeoutExpired:
                    state = "inspection timed out"
                print(f"{name}: {state or 'unavailable'}", flush=True)
        removals = [("rm", "-f", name) for name in reversed(self.containers)]
        removals.extend(("volume", "rm", name) for name in reversed(self.volumes))
        if self.network_created:
            removals.append(("network", "rm", self.network))
        errors = []
        for args in removals:
            try:
                status = command("docker", *args, check=False).returncode
            except subprocess.TimeoutExpired:
                status = "timed out"
            if status != 0:
                errors.append(f"{args[-1]} ({status})")
        if errors:
            message = (
                f"Failed to remove disposable Docker resources: {', '.join(errors)}"
            )
            if failed:
                print(message, flush=True)
            else:
                raise RuntimeError(message)

    def prepare(self):
        provider = self.work / "provider"
        bridge = self.work / "bridge"
        news = self.work / "news"
        for path in (provider, bridge, news):
            path.mkdir()
        bridge.chmod(0o755)
        for filename in (
            "cloud-bridge-password",
            "cloud-bridge-usenet-key",
            "radarr-key",
            "sonarr-key",
        ):
            (bridge / filename).write_text(secrets.token_hex(16))
            (bridge / filename).chmod(0o644)  # bridge UID reads via a read-only bind
        token, entry = (
            docker(
                "run",
                "--pull=never",
                "--rm",
                *self.container_flags,
                "--network",
                "none",
                "--entrypoint",
                "flodni",
                self.args.core,
                "auth",
                "new-token",
                "--name",
                "bridge-e2e",
                "--scopes",
                "library,upload",
            )
            .decode()
            .splitlines()
        )
        (bridge / "flodni-token").write_text(token)
        (bridge / "flodni-token").chmod(0o644)
        (provider / "tokens.json").write_text(
            json.dumps({"tokens": [json.loads(entry)]})
        )
        password = secrets.token_hex(16)
        (news / "news-password").write_text(password)
        (provider / "provider.json").write_text(
            json.dumps(
                {
                    "address": "fixtures:5630",
                    "username": "synthetic",
                    "password": password,
                    "connections": 4,
                    "catalog_quota_bytes": 134217728,
                }
            )
        )
        (provider / "provider.json").chmod(0o600)
        config = {
            "auth_tokens_file": "/fixtures-secrets/tokens.json",
            "pump_on_open": False,
            "physical_source_path": "/mnt/flodni-real",
            "fuse_mount_path": MOUNT,
        }
        if self.args.enforce:
            config.update(
                torrent_import_readiness=True,
                warm_on_add=True,
                warmup_dir="/state/warmup",
                warmup_head_size_mb=16,
                warmup_tail_size_mb=4,
                disk_warmup_quota_gb=1,
            )
        (provider / "config.json").write_text(json.dumps(config))
        command(
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            str(self.certificate_days),
            "-subj",
            "/CN=fixtures",
            "-addext",
            "subjectAltName=DNS:fixtures",
            "-keyout",
            str(news / "news.key"),
            "-out",
            str(news / "news.crt"),
        )
        (provider / "news.crt").write_bytes((news / "news.crt").read_bytes())
        docker("network", "create", "--internal", *self.labels, self.network)
        self.network_created = True
        self.stage = self.volume("stage")
        self.library = self.volume("library")
        self.bridge_state = self.volume("bridge-state")
        self.core_state = self.volume("core-state")
        self.core_source = self.volume("core-source")
        docker(
            "run",
            "--pull=never",
            "--rm",
            *self.container_flags,
            "--network",
            "none",
            "--user",
            "0",
            "--entrypoint",
            "sh",
            "-v",
            f"{self.stage}:{STAGE}",
            "-v",
            f"{self.bridge_state}:/state",
            self.args.bridge,
            "-ec",
            'chown 65534:65534 /state "$1"',
            "sh",
            STAGE,
        )
        self.start(
            "fixtures",
            self.args.bridge,
            [
                "--user",
                "0",
                "--entrypoint",
                "python3",
                "-v",
                f"{HERE / 'fixtures.py'}:/fixtures.py:ro",
                "-v",
                f"{news}:/fixtures-secrets:ro",
                "-v",
                f"{bridge}:/run/secrets:ro",
            ],
            "-B",
            "/fixtures.py",
            "serve",
        )

    def start_core(self):
        self.start(
            "flodni",
            self.args.core,
            [
                "--device",
                "/dev/fuse",
                "--cap-add",
                "SYS_ADMIN",
                "--security-opt",
                "apparmor:unconfined",
                "-v",
                f"{self.core_state}:/state",
                "-v",
                f"{self.core_source}:/mnt/flodni-real",
                "-v",
                f"{self.stage}:{STAGE}",
                "-v",
                f"{self.stage}:{READ_ONLY_STAGE}:ro",
                "-v",
                f"{self.library}:/library",
                "-v",
                f"{self.work / 'provider'}:/fixtures-secrets:ro",
                "-v",
                f"{self.work / 'provider' / 'config.json'}:/config.json:ro",
                "-e",
                f"FLODNI_MOUNT_PATH={MOUNT}",
                "-e",
                "FLODNI_USENET_CONFIG=/fixtures-secrets/provider.json",
                "-e",
                "SSL_CERT_FILE=/fixtures-secrets/news.crt",
            ],
        )
        wait_for("Flodni FUSE and engine readiness", self.core_ready)
        self.execute(
            "flodni", "sh", "-ec", 'grep -q " $1 fuse" /proc/mounts', "sh", MOUNT
        )

    def core_ready(self):
        name = self.name("flodni")
        if (
            command(
                "docker", "exec", name, "flodni", "healthcheck", check=False
            ).returncode
            == 0
        ):
            return True
        try:
            state = command(
                "docker",
                "inspect",
                "--format",
                "{{.State.Status}}",
                name,
                check=False,
                timeout=5,
            )
        except (OSError, subprocess.SubprocessError):
            return False
        if not state.returncode and state.stdout.strip() in (b"exited", b"dead"):
            raise RuntimeError(
                f"Flodni exited before readiness ({core_exit_reason(name)})"
            )
        return False

    def start_bridge(self, image):
        self.start(
            "bridge",
            image,
            [
                "--read-only",
                "--cap-drop=ALL",
                "--security-opt=no-new-privileges",
                "-v",
                f"{self.bridge_state}:/state",
                "-v",
                f"{self.stage}:{STAGE}",
                "-v",
                f"{self.work / 'bridge'}:/run/secrets:ro",
                "-e",
                f"CLOUD_ROOT={MOUNT}",
                "-e",
                "RADARR_URL=http://fixtures:9080",
                "-e",
                "FLODNI_USENET_ENABLED=1",
                "-e",
                "FLODNI_USENET_CONNECTIONS=4",
                "-e",
                "FLODNI_USENET_CATALOG_QUOTA_BYTES=134217728",
                "-e",
                "BRIDGE_PUBLIC_TRACKERS=udp://fixtures:6970/announce",
                *(
                    ["-e", "BRIDGE_TORRENT_READINESS=enforce"]
                    if self.args.enforce
                    else []
                ),
            ],
        )
        wait_for(
            "authenticated bridge and Flodni Usenet readiness",
            lambda: (
                command(
                    "docker",
                    "exec",
                    self.name("bridge"),
                    "python3",
                    "-B",
                    "/app/flodni_bridge.py",
                    "--check-usenet",
                    check=False,
                ).returncode
                == 0
            ),
        )
        reply = self.call("/api/v2/auth/login", method="POST", login=True)
        require(reply["body"] == "Ok." and reply["cookie"], "qBittorrent login failed")
        self.cookie = reply["cookie"]

    def remove(self, role):
        name = self.name(role)
        docker("stop", "--time", "2" if role == "bridge" else "15", name)
        docker("rm", name)
        self.containers.remove(name)

    def call(self, endpoint, **args):
        data = json.dumps({"path": endpoint, **args}).encode()
        reply = json.loads(
            self.execute("fixtures", "python3", "-B", "/fixtures.py", "call", data=data)
        )
        require(
            reply["status"] == 200, f"Unexpected HTTP {reply['status']} for {endpoint}"
        )
        return reply

    def qb(self, endpoint, **args):
        return self.call(
            f"/api/v2/torrents/{endpoint}", headers={"Cookie": self.cookie}, **args
        )["body"]

    def sab(self, mode, **query):
        return json.loads(self.call("/api", query={"mode": mode, **query})["body"])

    def seed_torrent(self):
        seeder_output = self.volume("seeder-output")
        self.start(
            "seeder",
            self.args.seeder,
            ["-v", f"{seeder_output}:/e2e"],
            "-flodni",
            "fixtures",
        )

        def seeding():
            running = docker(
                "inspect", "--format", "{{.State.Running}}", self.name("seeder")
            )
            require(
                running.strip() == b"true",
                "Fixture seeder exited before becoming ready",
            )
            return (
                command(
                    "docker",
                    "exec",
                    self.name("seeder"),
                    "test",
                    "-s",
                    "/e2e/expected.sha256",
                    check=False,
                ).returncode
                == 0
            )

        wait_for("private torrent and its expected payload", seeding, timeout=120)
        info_hash = self.execute("seeder", "cat", "/e2e/hash")
        require(
            re.fullmatch(rb"[0-9a-f]{40}", info_hash)
            and info_hash == self.execute("fixtures", "cat", "/tmp/fixture.hash"),
            "Seeder and captured torrent identities disagree",
        )
        return info_hash.decode()

    def torrent_info(self, info_hash):
        return json.loads(self.qb("info", query={"hashes": info_hash}))

    def submit_torrent(self, info_hash):
        result = self.qb(
            "add", method="POST", query={"category": MOVIE}, upload="torrent"
        )
        require(result == "Ok.", "The qBittorrent add was refused")

        def completed():
            rows = self.torrent_info(info_hash)
            if rows:
                job = rows[0]
                require(
                    job["state"] != "error", f"Torrent job failed: {job['message']}"
                )
                if job["progress"] == 1:
                    return job
                if self.args.enforce:
                    require(
                        job["hash"] == info_hash
                        and job["progress"] == 0
                        and job["state"] != "stoppedUP"
                        and job["completion_on"] < 0
                        and job["content_path"] == job["save_path"] == "",
                        "Unexpected pending torrent state or import path",
                    )
            return None

        return wait_for("completed qBittorrent job", completed, timeout=160)

    def verify_torrent_readiness(self, info_hash, size):
        # This fresh stack has exactly one torrent. Check both logs before
        # the fixture makes its own requests with the same scoped token.
        try:
            bridge = docker("logs", "--tail", "200", self.name("bridge"), timeout=5)
            core = docker("logs", "--tail", "200", self.name("flodni"), timeout=5)
        except (OSError, subprocess.SubprocessError):
            raise RuntimeError("Torrent readiness evidence unavailable") from None
        require(
            any(
                re.fullmatch(
                    rb"\d{4}-\d\d-\d\d \d\d:\d\d:\d\d Torrent readiness verified", line
                )
                for line in bridge.splitlines()
            ),
            "Missing Bridge readiness evidence",
        )
        require(
            any(
                line.startswith(b"[GoProxy] ")
                and line.endswith(
                    b'[Control] token "bridge-e2e" POST "/api/library/readiness"'
                )
                for line in core.splitlines()
            ),
            "Missing Core readiness evidence",
        )

        # Core sorts this fixture's uppercase video before a-readme.txt
        # and numbers from one. The client's video list starts at zero.
        target = {
            "hash": info_hash,
            "size": size,
            "file_index": 1,
            "fuse_path": f"movies/Flodni_E2E_2026_1080p_{info_hash[-8:]}.mkv",
        }
        changed_hash = ("0" if info_hash[0] != "0" else "1") + info_hash[1:]
        for change, expected in (
            ({}, "sampled"),
            ({"hash": changed_hash}, "mismatch"),
            ({"file_index": 2}, "mismatch"),
        ):
            reply = self.call(
                "/api/library/readiness", method="POST", target=target | change
            )
            require(
                json.loads(reply["body"]) == {"outcome": expected},
                "Unexpected Core readiness verdict",
            )
        print(
            "PASS Bridge readiness evidence and independent Core identity checks",
            flush=True,
        )

    def torrent_source(self, job, info_hash):
        # Pin the fixture independently of the link and the client file listing.
        folder = job["content_path"]
        require(
            job["hash"] == info_hash
            and job["category"] == MOVIE
            and job["name"] == RELEASE
            and job["state"] == "stoppedUP"
            and job["progress"] == 1
            and re.fullmatch(
                re.escape(f"{STAGE}/{MOVIE}/{RELEASE}.") + "[0-9a-f]{32}", folder
            ),
            "Unexpected torrent job or staging directory",
        )
        files = json.loads(self.qb("files", query={"hash": info_hash}))
        name = f"Flodni_E2E_2026_1080p_{info_hash[-8:]}.mkv"
        require(
            len(files) == 1
            and files[0]["index"] == 0
            and files[0]["name"] == name
            and files[0]["progress"] == 1
            and files[0]["size"] == job["size"] == job["total_size"],
            "Unexpected qBittorrent file mapping",
        )
        source = f"{folder}/{name}"
        require(
            self.execute("flodni", "readlink", source)
            == f"{MOUNT}/movies/{name}\n".encode(),
            "Unexpected staged torrent target",
        )
        return source

    def observe_staged_torrent(self, job, info_hash):
        source = self.torrent_source(job, info_hash)
        reference, size = self.torrent_reference()
        mounted_size = self.execute(
            "flodni", "timeout", "10", "stat", "-Lc", "%s", source
        )
        require(
            size == job["size"] == int(mounted_size),
            "Staged torrent length differs from seeder",
        )
        expected = self.read_blocks("seeder", reference, 0, 1)
        # The default INFO log uses the physical stub path. Never print raw logs.
        marker = (
            f"=== RELEASE VIRTUAL === path=/mnt/flodni-real/movies/{Path(source).name}"
        ).encode()

        def releases():
            try:
                lines = docker("logs", "--tail", "200", self.name("flodni"), timeout=5)
            except (OSError, subprocess.SubprocessError):
                raise RuntimeError("Torrent release evidence unavailable") from None
            return sum(
                line.startswith(b"[GoProxy] ") and line.endswith(marker)
                for line in lines.splitlines()
            )

        require(releases() == 0, "Torrent already opened before staged read")
        for count in (1, 2):
            require(
                self.read_blocks("flodni", source, 0, 1) == expected,
                "Staged torrent header differs from seeder",
            )
            wait_for(
                "torrent handle release",
                lambda count=count: releases() == count,
                timeout=10,
            )
        self.assert_canary_silent()
        print("PASS staged torrent header, reopen and FUSE handle releases", flush=True)
        return source

    def remove_torrent(self, job):
        self.qb(
            "delete",
            method="POST",
            form={"hashes": job["hash"], "deleteFiles": "true"},
        )
        self.assert_missing(job["content_path"])
        require(not self.torrent_info(job["hash"]), "Torrent history not cleared")

    def assert_canary_silent(self, controls=1):
        require(
            self.execute("fixtures", "cat", "/tmp/fixture-canary") == b"1\n" * controls,
            "Private torrent contacted the configured public tracker canary",
        )

    def submit_nzb(self, case, expected):
        reply = json.loads(
            self.call(
                "/api",
                method="POST",
                query={
                    "mode": "addfile",
                    "cat": NZB_CATEGORY,
                },
                upload=case,
            )["body"]
        )
        require(reply["status"] is True, f"SAB upload for {case} was refused")
        (uid,) = reply["nzo_ids"]
        mode = "queue" if expected == "Paused" else "history"
        other_mode = "history" if mode == "queue" else "queue"

        def find():
            for listing in (mode, other_mode):
                rows = self.sab(listing, category=NZB_CATEGORY)[listing]["slots"]
                for row in rows:
                    if row["nzo_id"] != uid or row["status"] == "Queued":
                        continue
                    require(
                        row["status"] == expected,
                        f"{case}: expected {expected}, got {row['status']}",
                    )
                    return row
            return None

        return wait_for(f"SAB {case} to become {expected}", find, timeout=160)

    def remove_nzb(self, row, mode="history"):
        require(
            self.sab(
                mode,
                name="delete",
                value=row["nzo_id"],
                category=NZB_CATEGORY,
                del_files=1,
            )["status"]
            is True,
            "SAB cleanup failed",
        )

    def nzb_source(self, job):
        return self.execute(
            "flodni",
            "sh",
            "-ec",
            'set -- "$1"/*.mkv; test "$#" -eq 1; test -L "$1"; printf "%s" "$1"',
            "sh",
            job["storage"],
        ).decode()

    def install_importer(self):
        docker(
            "cp",
            str(HERE.parent / "cloud-import"),
            f"{self.name('flodni')}:/tmp/cloud-import",
        )
        self.execute("flodni", "chmod", "+x", "/tmp/cloud-import")

    def import_media(self, source, dest):
        target = self.execute("flodni", "readlink", source)
        require(
            target.startswith(f"{MOUNT}/".encode()), "Staged link points outside FUSE"
        )
        staging = STAGE
        if source.startswith(f"{STAGE}/{NZB_CATEGORY}/"):
            source = READ_ONLY_STAGE + source.removeprefix(STAGE)
            staging = READ_ONLY_STAGE
        result = self.execute(
            "flodni",
            "env",
            "Radarr_TransferMode=Move",
            f"LINK_ROOT={staging}",
            f"CLOUD_ROOT={MOUNT}",
            "/tmp/cloud-import",
            source,
            dest,
        )
        require(
            result.strip() == b"[MoveStatus] MoveComplete",
            "cloud-import did not move or recreate link",
        )
        require(
            self.execute("flodni", "readlink", dest) == target,
            "cloud-import changed link target",
        )
        return target

    def assert_missing(self, path):
        self.execute(
            "flodni", "sh", "-ec", 'test ! -e "$1" && test ! -L "$1"', "sh", path
        )

    def read_blocks(self, role, path, offset, blocks):
        data = self.execute(
            role,
            "timeout",
            "40",
            "dd",
            f"if={path}",
            f"bs={PAGE}",
            f"skip={offset}",
            f"count={blocks}",
            "status=none",
            timeout=50,
        )
        require(len(data) == blocks * PAGE, f"Short read at page {offset}")
        return data

    def torrent_reference(self):
        reference = self.execute(
            "seeder",
            "sh",
            "-ec",
            'set -- /tmp/seeder-data*/*/*.mkv; test "$#" -eq 1; printf "%s" "$1"',
        ).decode()
        size = int(self.execute("seeder", "stat", "-c", "%s", reference))
        return reference, size

    def compare_torrent(self, dest):
        reference, size = self.torrent_reference()
        require(
            int(self.execute("flodni", "stat", "-L", "-c", "%s", dest)) == size,
            "Wrong torrent length",
        )
        for offset in (0, (size // PAGE) // 2, size // PAGE - 2):
            actual = self.read_blocks("flodni", dest, offset, 2)
            expected = self.read_blocks("seeder", reference, offset, 2)
            require(actual == expected, f"Torrent bytes differ at page {offset}")
        tail = 'size=$(stat -Lc %s "$1"); tail -c "$((size % 4096 + 4096))" "$1"'
        require(
            self.execute(
                "flodni", "timeout", "40", "sh", "-ec", tail, "sh", dest, timeout=50
            )
            == self.execute("seeder", "sh", "-ec", tail, "sh", reference),
            "Wrong torrent final bytes",
        )

    def compare_nzb(self, dest, case):
        expected = b"".join(
            self.execute(
                "fixtures", "python3", "-B", "/fixtures.py", "chunk", case, str(n)
            )
            for n in range(1, 6)
        )
        size = int(self.execute("flodni", "stat", "-L", "-c", "%s", dest))
        require(size == len(expected), "Wrong Usenet length")
        for position in (0, 3 * ARTICLE_SIZE // PAGE - 1, len(expected) // PAGE - 2):
            data = self.read_blocks("flodni", dest, position, 2)
            require(
                data == expected[position * PAGE : (position + 2) * PAGE],
                f"Usenet bytes differ at page {position}",
            )
        require(
            self.execute("flodni", "timeout", "40", "cat", dest, timeout=50)
            == expected,
            "Full Usenet byte comparison failed",
        )

    def check_rejections(self):
        before = self.execute("flodni", "ls", "-1", f"{MOUNT}/usenet")
        for case, reason in (
            ("gap", "nzb_segment_gap"),
            ("missing", "article_missing"),
        ):
            row = self.submit_nzb(case, "Failed")
            require(row["storage"] == "", f"Rejected {case} job exported storage")
            require(
                row["fail_message"].endswith(f", {reason})"),
                f"Wrong rejection reason for {case}",
            )
            require(
                "synthetic-private-marker" not in row["fail_message"],
                "Provider reply leaked to SAB",
            )
            require(
                "@fixture.invalid" not in row["fail_message"],
                "Article ID leaked to SAB",
            )
            self.remove_nzb(row)
        row = self.submit_nzb("corrupt", "Paused")
        require(row["status"] == "Paused", "A corrupt endpoint must hold the job")
        self.remove_nzb(row, "queue")
        require(
            self.execute("flodni", "ls", "-1", f"{MOUNT}/usenet") == before,
            "Rejected or held NZB left a mount entry",
        )
        print(
            "PASS strict NZB gap, confirmed provider miss, and corrupt boundary hold",
            flush=True,
        )

        # A bad body in the middle passes admission's STAT. FUSE still checks
        # its checksum on demand and returns an I/O error for that range.
        row = self.submit_nzb("corrupt-middle", "Completed")
        source = self.nzb_source(row)
        position = 2 * ARTICLE_SIZE // PAGE
        failure = command(
            "docker",
            "exec",
            self.name("flodni"),
            "env",
            "LC_ALL=C",
            "timeout",
            "40",
            "dd",
            f"if={source}",
            f"bs={PAGE}",
            f"skip={position}",
            "count=1",
            timeout=50,
            check=False,
        )
        require(
            failure.returncode == 1
            and not failure.stdout
            and b"Input/output error" in failure.stderr,
            "Corrupt middle range did not fail closed",
        )
        self.remove_nzb(row)
        self.assert_missing(row["storage"])
        print("PASS corrupt middle article fails closed during FUSE read", flush=True)

    def run(self):
        self.prepare()
        self.start_core()
        self.start_bridge(self.args.previous_bridge or self.args.bridge)
        self.install_importer()

        torrent_dest = "/library/Torrent.mkv"
        nzb_dest = "/library/Usenet.mkv"
        self.execute("fixtures", "python3", "-B", "/fixtures.py", "check-canary")
        info_hash = self.seed_torrent()
        torrent_job = self.submit_torrent(info_hash)
        if self.args.enforce:
            _, size = self.torrent_reference()
            self.verify_torrent_readiness(info_hash, size)
        self.assert_canary_silent()
        torrent_source = self.observe_staged_torrent(torrent_job, info_hash)
        torrent_target = self.import_media(torrent_source, torrent_dest)
        self.assert_missing(torrent_source)
        self.compare_torrent(torrent_dest)
        if self.args.enforce:
            self.assert_canary_silent()
            print(
                "PASS enforced torrent publication, import and byte ranges", flush=True
            )
            return
        original = self.submit_nzb("original", "Completed")
        original_source = self.nzb_source(original)
        original_target = self.import_media(original_source, nzb_dest)
        require(
            self.nzb_source(original) == original_source,
            "SAB Move removed the staged link",
        )
        self.compare_nzb(nzb_dest, "original")
        print("PASS qBittorrent and SAB imports and real FUSE byte ranges", flush=True)

        self.remove("bridge")
        self.compare_torrent(torrent_dest)
        self.compare_nzb(nzb_dest, "original")
        self.start_bridge(self.args.bridge)
        require(
            self.torrent_info(info_hash) == [torrent_job],
            "Bridge replacement lost the completed torrent",
        )
        history = self.sab("history", category=NZB_CATEGORY)["history"]["slots"]
        require(
            any(
                row["nzo_id"] == original["nzo_id"] and row["status"] == "Completed"
                for row in history
            ),
            "Bridge replacement lost the completed NZB",
        )
        self.check_rejections()

        upgraded = self.submit_nzb("upgrade", "Completed")
        upgraded_source = self.nzb_source(upgraded)
        require(
            self.import_media(upgraded_source, nzb_dest) != original_target,
            "Media upgrade retained the old target",
        )
        self.compare_nzb(nzb_dest, "upgrade")
        if self.args.previous_bridge:
            previous_job = torrent_job
            # Deleting through qBittorrent clears only bridge history and
            # staging. The existing library link must still read from FUSE.
            self.remove_torrent(previous_job)
            self.compare_torrent(torrent_dest)
            torrent_job = self.submit_torrent(info_hash)
            require(
                torrent_job["content_path"] != previous_job["content_path"],
                "Candidate torrent submission reused the previous staging directory",
            )
            candidate_source = self.torrent_source(torrent_job, info_hash)
            require(
                self.execute("flodni", "readlink", candidate_source) == torrent_target,
                "Candidate staging did not link to the original FUSE file",
            )
            self.compare_torrent(candidate_source)
            self.assert_canary_silent()

            self.remove("bridge")
            self.start_bridge(self.args.previous_bridge)
            require(
                self.torrent_info(info_hash) == [torrent_job],
                "Bridge rollback lost the candidate torrent history",
            )
            require(
                self.torrent_source(torrent_job, info_hash) == candidate_source,
                "Bridge rollback changed the candidate staging path",
            )
            require(
                self.execute("flodni", "readlink", candidate_source) == torrent_target,
                "Bridge rollback changed the candidate staging link",
            )
            self.compare_torrent(candidate_source)
            history = self.sab("history", category=NZB_CATEGORY)["history"]["slots"]
            require(
                any(
                    row["nzo_id"] == upgraded["nzo_id"] and row["status"] == "Completed"
                    for row in history
                ),
                "Bridge rollback lost the completion written by the replacement image",
            )
            self.compare_torrent(torrent_dest)
            self.compare_nzb(nzb_dest, "upgrade")
            self.remove("bridge")
            self.start_bridge(self.args.bridge)
            print(
                "PASS bridge image rollback reads state written by the replacement image",
                flush=True,
            )
        self.remove_nzb(original)
        self.assert_missing(original["storage"])
        self.remove_nzb(upgraded)
        self.assert_missing(upgraded["storage"])
        self.remove_torrent(torrent_job)
        require(
            not self.sab("history", category=NZB_CATEGORY)["history"]["slots"],
            "SAB history not cleared",
        )
        self.remove("flodni")
        self.start_core()
        self.compare_torrent(torrent_dest)
        self.compare_nzb(nzb_dest, "upgrade")
        # Give delayed tracker traffic a chance to reach a canary that is
        # still listening, then send another positive control.
        time.sleep(2)
        self.execute("fixtures", "python3", "-B", "/fixtures.py", "check-canary")
        self.assert_canary_silent(controls=2)
        print(
            "PASS bridge recreation, media upgrade, client cleanup, and core restart",
            flush=True,
        )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--core", default="flodni:ci")
    parser.add_argument("--seeder", default="flodni-e2e-seeder:ci")
    parser.add_argument("--bridge", default="flodni-bridge:ci")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument(
        "--enforce",
        action="store_true",
        help="Qualify torrent readiness on a fresh current-image stack",
    )
    mode.add_argument(
        "--previous-bridge",
        help="Optional compatible older image for the replacement test",
    )
    args = parser.parse_args()
    images = dict.fromkeys(
        filter(None, (args.core, args.seeder, args.bridge, args.previous_bridge))
    )
    for image in images:
        images[image] = (
            docker("image", "inspect", "--format", "{{.Id}}", image).decode().strip()
        )
        print(f"Using {image} {images[image]}", flush=True)
    if args.previous_bridge and images[args.previous_bridge] == images[args.bridge]:
        parser.error("--previous-bridge and --bridge resolve to the same image ID")
    with tempfile.TemporaryDirectory(prefix="flodni-bridge-e2e-") as temp:
        stack = Stack(args, Path(temp))
        passed = False
        try:
            stack.run()
            passed = True
        finally:
            stack.close(failed=not passed)


if __name__ == "__main__":
    main()
