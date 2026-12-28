"""Opt-in real client imports through a disposable Core FUSE mount."""

import argparse
import contextlib
import hashlib
import json
import os
import re
import secrets
import signal
import sys
import tempfile
from collections import Counter
from pathlib import Path

if __package__:
    from . import run
else:
    import run

HERE = Path(__file__).resolve().parent
USER = f"{run.ARR_UID}:{run.ARR_GID}"
CHECK = ("python3", "-B", "/app/flodni_bridge.py")
ID = r"[0-9a-f]{64}"


class CheckFailed(RuntimeError):
    """Only harness-owned messages are safe to print."""


def require(condition, message):
    if not condition:
        raise CheckFailed(message)


def local_images(args, config):
    endpoint = (
        os.environ.get("DOCKER_HOST")
        or run.docker(
            "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"
        ).stdout.strip()
    )
    require(re.fullmatch(r"unix:///[^\s]+", endpoint), "local Docker socket required")
    # Freeze this endpoint and avoid injecting proxies from the CLI config.
    os.environ.pop("DOCKER_CONTEXT", None)
    os.environ.update(DOCKER_HOST=endpoint, DOCKER_CONFIG=str(config))
    require(run.APPS == run.DEFAULT_APPS, "use the pinned client versions")
    images = {"core": args.core, "bridge": args.bridge, "seeder": args.seeder}
    images.update({k: row[0] for k, row in run.DEFAULT_APPS.items()})
    for key, image in images.items():
        require(
            re.fullmatch(r"[a-z0-9][a-zA-Z0-9./:@_-]*", image),
            "invalid image reference",
        )
        digest = run.docker("image", "inspect", "-f", "{{.Id}}", image).stdout.strip()
        require(re.fullmatch("sha256:" + ID, digest), "local image unavailable")
        images[key] = digest
    return images


class Resources(contextlib.AbstractContextManager):
    """Clean by exact IDs, including labeled orphans after a create timeout."""

    def __init__(self):
        self.name = "flodni-chain-" + secrets.token_hex(12)
        self.label = "flodni.chain=" + self.name
        self.created = []

    def network(self):
        run.docker("network", "create", "--internal", "--label", self.label, self.name)
        internal = run.docker("network", "inspect", "-f", "{{.Internal}}", self.name)
        require(internal.stdout.strip() == "true", "external routing enabled")

    def start(self, role, image, flags=(), command=(), *, prepare=False):
        args = [
            "create",
            "--pull=never",
            "--name",
            f"{self.name}-{role}",
            "--label",
            self.label,
            "--network",
            "none" if prepare else self.name,
        ]
        if not prepare:
            args.extend(["--dns=127.0.0.1", "--network-alias", role])
        container = run.docker(*args, *flags, image, *command).stdout.strip()
        require(re.fullmatch(ID, container), "unexpected container ID")
        self.created.append(container)
        run.docker("start", container)
        if prepare:
            result = run.run_command(
                ["docker", "wait", container], "fixture preparation", timeout=600
            )
            require(result.stdout.strip() == "0", f"{role} preparation failed")
        return container

    def listed(self, *kind):
        values = run.docker(
            *kind,
            "-aq" if kind == ("ps",) else "-q",
            "--no-trunc",
            "--filter",
            "label=" + self.label,
        ).stdout.split()
        require(all(re.fullmatch(ID, item) for item in values), "invalid cleanup list")
        return set(values)

    def __exit__(self, *exc):
        # A first SIGTERM can also arrive during ordinary teardown. Deliver
        # it after the ownership check and before starting another stack.
        previous = signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGTERM})
        try:
            self.cleanup()
        except CheckFailed:
            # Keep the cleanup warning if cancellation arrived during the
            # final scan. Only the CLI owns and restores this handler.
            if signal.getsignal(signal.SIGTERM) is terminate:
                signal.signal(signal.SIGTERM, signal.SIG_IGN)
            raise
        finally:
            signal.pthread_sigmask(signal.SIG_SETMASK, previous)

    def cleanup(self):
        # Don't abandon other fixtures if a single cleanup request times out.
        def remove(*args):
            with contextlib.suppress(RuntimeError):
                run.docker(*args, check=False)

        for cid in reversed(self.created):
            remove("rm", "-fv", cid)
        with contextlib.suppress(RuntimeError):
            for cid in self.listed("ps"):
                remove("rm", "-fv", cid)
        with contextlib.suppress(RuntimeError):
            for network in self.listed("network", "ls"):
                remove("network", "rm", network)
        try:
            remaining = self.listed("ps") or self.listed("network", "ls")
        except RuntimeError:
            raise CheckFailed("Could not verify fixture cleanup") from None
        require(not remaining, "Fixture cleanup incomplete")


# Run the pinned Core and its own mount helper in the client's mount namespace.
# The client image need not use the same libc. Never replace its system loader.
EXTRACT = """
mkdir /kit
cp /usr/local/bin/flodni /kit/flodni
cp /usr/bin/fusermount3 /kit/mount-helper
for binary in /kit/flodni /kit/mount-helper; do
    ldd "$binary" | awk '/=> \\// {print $3} $1 ~ /^\\// {print $1}' |
    while read -r lib; do cp -L "$lib" /kit/; done
done
test -x /kit/ld-linux-*.so.*
chmod 755 /kit/*
"""


def prepare(root, images):
    kit = root / "kit"
    with Resources() as setup:
        core = setup.start(
            "runtime",
            images["core"],
            ("--entrypoint", "sh"),
            ("-ec", EXTRACT),
            prepare=True,
        )
        run.docker("cp", core + ":/kit", str(kit))
        for tool, binary in (("engine", "flodni"), ("fusermount3", "mount-helper")):
            script = kit / tool
            script.write_text(
                f'#!/bin/sh\nexec /kit/ld-linux-*.so.* --library-path /kit /kit/{binary} "$@"\n'
            )
            script.chmod(0o555)
        bridge = setup.start(
            "helper", images["bridge"], command=("--version",), prepare=True
        )
        run.docker(
            "cp", bridge + ":/usr/local/bin/cloud-import", str(root / "cloud-import")
        )
        # Build once using the existing seeder stage and its offline module cache.
        seed = setup.start(
            "build",
            images["seeder"],
            (
                *run.mount(
                    HERE / "testdata/import_test.go",
                    "/src/tests/e2e/seeder/import_test.go",
                    True,
                ),
                "--entrypoint",
                "go",
                "-e",
                "GOPROXY=off",
                "-e",
                "GOTOOLCHAIN=local",
                "-e",
                "GOMAXPROCS=2",
            ),
            ("test", "-c", "-o", "/tmp/seed", "./tests/e2e/seeder"),
            prepare=True,
        )
        run.docker("cp", seed + ":/tmp/seed", str(root / "seed"))


def mounted(text):
    rows = [
        line.split() for line in text.splitlines() if line.split()[1:2] == [run.VIRTUAL]
    ]
    return (
        len(rows) == 1
        and rows[0][0] == "flodni"
        and len(rows[0]) >= 3
        and rows[0][2].split(".")[0] == "fuse"
    )


def core_ready(app):
    probe = run.docker(
        "exec",
        app.container,
        "sh",
        "-c",
        "test ! -f /state/exited || exit 1; /kit/engine healthcheck >/dev/null || exit 2; cat /proc/mounts",
        check=False,
    )
    require(probe.returncode in (0, 2), "Core exited during startup")
    if probe.returncode:
        return False
    require(mounted(probe.stdout), "missing Core FUSE mount")
    return True


def start_core(app):
    run.docker(
        "exec",
        "-d",
        app.container,
        "sh",
        "-ec",
        """
        mkdir -p /state/STATE /state/logs /mnt/flodni-real /cloud/virtual
        cd /state
        export PATH=/kit:$PATH
        export SSL_CERT_FILE=/provider/news.crt
        export FLODNI_USENET_CONFIG=/provider/provider.json
        /kit/engine --path /state /mnt/flodni-real /cloud/virtual &
        echo $! >core.pid
        wait "$!" || { echo failed >exited; exit 1; }
        echo stopped >exited
    """,
    )
    run.wait("Core and FUSE", lambda: core_ready(app), timeout=100)


def stop_core(app):
    run.docker(
        "exec",
        app.container,
        "sh",
        "-ec",
        """
        cd /state
        pid=$(cat core.pid)
        test "$(readlink /proc/$pid/exe)" = "$(echo /kit/ld-linux-*.so.*)"
        kill -TERM "$pid"
        for tick in $(seq 1 45); do
            if test -s exited; then
                grep -qx stopped exited
                ! grep -q ' /cloud/virtual ' /proc/mounts || exit 1
                mv exited previous
                exit 0
            fi
            sleep 1
        done
        exit 1
    """,
    )


def read_link(app, library, protocol, digest):
    links = list(library.rglob("*.mkv"))
    require(len(links) == 1 and links[0].is_symlink(), "expected one library symlink")
    path = links[0]
    target = path.readlink()
    group = (
        "usenet" if protocol == "nzb" else ("tv" if app.name == "sonarr" else "movies")
    )
    require(
        ".." not in target.parts and target.is_relative_to(Path(run.VIRTUAL) / group),
        "wrong link destination",
    )
    name = "/library/" + str(path.relative_to(library))
    result = run.docker(
        "exec",
        "--user",
        USER,
        app.container,
        "sh",
        "-ec",
        """
        test "$(id -u)" != 0
        test "$(id -u)" = "$(id -u abc)"
        test "$(readlink "$1")" = "$2"
        exec sha256sum "$1"
        """,
        "sh",
        name,
        str(target),
        check=False,
    )
    require(
        not result.returncode and result.stdout.split()[:1] == [digest],
        "unexpected imported bytes",
    )
    return name, target


def history(app, rows):
    target = "episodeId" if app.name == "sonarr" else "movieId"
    require(
        len(rows) == 2
        and {row["eventType"] for row in rows} == {"grabbed", "downloadFolderImported"}
        and all(row.get(target) == 1 and row.get("downloadId") for row in rows)
        and rows[0]["downloadId"] == rows[1]["downloadId"]
        and rows[0]["id"] != rows[1]["id"],
        "unexpected client history",
    )
    return rows[0]["downloadId"], sorted((row["eventType"], row["id"]) for row in rows)


def counts(snapshot, category):
    require(snapshot["status"] == "ok", "Bridge statistics unavailable")
    totals = Counter()
    for day in snapshot["days"].values():
        for key, row in day.items():
            totals.update(
                {
                    (key, field): value
                    for field, value in row.items()
                    if not field.endswith("_polls") and value
                }
            )
    fields = (
        "posts",
        "items",
        "jobs",
        "staged",
        "client_imported_jobs",
        "client_grabbed_rows",
        "client_imported_rows",
    )
    require(
        totals == Counter((category, field) for field in fields),
        "unexpected Bridge counts",
    )


def credentials(h, app):
    provider = h.root / "provider"
    news = h.root / "news"
    news.mkdir()
    text = run.docker(
        "exec",
        app.container,
        "/kit/engine",
        "auth",
        "new-token",
        "--name",
        "fixture",
        "--scopes",
        "library,upload",
    ).stdout
    token, entry = text.splitlines()
    h.write(h.secret_dir / "flodni-token", token)
    h.write(h.secret_dir / "cloud-bridge-password", h.password)
    h.write(h.secret_dir / "cloud-bridge-usenet-key", h.sab_key)
    h.write(h.secret_dir / f"{app.name}-key", app.api_key())
    password = secrets.token_hex(16)
    (news / "news-password").write_text(password)
    (provider / "tokens.json").write_text(json.dumps({"tokens": [json.loads(entry)]}))
    (provider / "config.json").write_text(
        json.dumps(
            {
                "auth_tokens_file": "/provider/tokens.json",
                "pump_on_open": False,
                "physical_source_path": "/mnt/flodni-real",
                "fuse_mount_path": run.VIRTUAL,
            }
        )
    )
    (provider / "provider.json").write_text(
        json.dumps(
            {
                "address": "upstream:5630",
                "username": "synthetic",
                "password": password,
                "connections": 4,
                "catalog_quota_bytes": 134217728,
            }
        )
    )
    (provider / "provider.json").chmod(0o600)
    run.run_command(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            "1",
            "-subj",
            "/CN=upstream",
            "-addext",
            "subjectAltName=DNS:upstream",
            "-keyout",
            str(news / "news.key"),
            "-out",
            str(news / "news.crt"),
        ],
        "temporary news certificate",
        timeout=30,
    )
    (provider / "news.crt").write_bytes((news / "news.crt").read_bytes())


def fixture_source(h, images, resources, fixture):
    media = h.root / "input"
    media.mkdir()
    video = h.video("fixture", "blue").rename(media / (fixture["title"] + ".mkv"))
    with video.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    h.release({})
    if fixture["protocol"] == "torrent":
        resources.start(
            "seeder",
            images["seeder"],
            (
                *run.mount(h.root.parent / "seed", "/seed", True),
                *run.mount(media, "/input", True),
                *run.mount(h.fixtures, "/output"),
                "--entrypoint",
                "/seed",
                "-e",
                "GOMAXPROCS=2",
            ),
            ("-test.run=^TestImportSeed$", "-test.timeout=20m"),
        )
        run.wait(
            "verified private seed",
            (h.fixtures / "private.torrent").is_file,
            timeout=90,
        )
    resources.start(
        "upstream",
        images["bridge"],
        (
            "--user",
            "0",
            "--entrypoint",
            "python3",
            *run.mount(media, "/input", True),
            *run.mount(h.fixtures, "/fixtures", True),
            *run.mount(h.root / "news", "/fixtures-secrets", True),
            *run.mount(HERE.parent / "e2e/fixtures.py", "/fixtures.py", True),
            *run.mount(HERE / "upstream.py", "/upstream.py", True),
            *run.mount(HERE / "mounted_source.py", "/source.py", True),
        ),
        ("-B", "/source.py"),
    )
    return digest


def start_client(h, images, resources, name):
    app = run.Arr(resources.name, name, h.root / "config")
    base = h.root.parent
    library = h.libraries / name
    for directory in (app.config, library, h.root / "state"):
        directory.mkdir()
        directory.chmod(0o777)
    # As in the application suite, separate torrent imports from whole-second
    # grab and staging timestamps even on an automatic refresh.
    wrapper = h.root / "import"
    wrapper.write_text(f"""#!/bin/sh
case "$1" in {run.STAGING}/*-cloud/*/*) sleep 1 ;; esac
exec /usr/local/bin/cloud-import-real "$@"
""")
    wrapper.chmod(0o555)
    (h.root / "provider").mkdir()
    resources.start(
        name,
        images[name],
        (
            "--device",
            "/dev/fuse",
            "--cap-add",
            "SYS_ADMIN",
            "--security-opt",
            "apparmor:unconfined",
            "--network-alias",
            "flodni",
            "-e",
            f"PUID={run.ARR_UID}",
            "-e",
            f"PGID={run.ARR_GID}",
            "-e",
            "MKV_PROXY_CONFIG_PATH=/provider/config.json",
            *run.mount(base / "kit", "/kit", True),
            *run.mount(h.root / "provider", "/provider", True),
            *run.mount(app.config, "/config"),
            *run.mount(library, "/library"),
            *run.mount(h.staging, run.STAGING),
            *run.mount(wrapper, "/usr/local/bin/cloud-import", True),
            *run.mount(base / "cloud-import", "/usr/local/bin/cloud-import-real", True),
        ),
    )
    app.ready()
    run.docker("stop", app.container)
    run.seed_app(name, app.config)
    run.docker("start", app.container)
    app.ready()
    credentials(h, app)
    return app


def wait_bridge(bridge):
    run.wait(
        "Bridge and news readiness",
        lambda: (
            run.docker("exec", bridge, *CHECK, "--check-usenet", check=False).returncode
            == 0
        ),
    )


def verify(h, app, bridge, fixture, digest):
    app.refresh_downloads(confirm=True)
    name = app.name
    protocol = fixture["protocol"]
    category = name + ("-cloud" if protocol == "torrent" else "-usenet")
    journal = "torrents.json" if protocol == "torrent" else "usenet.json"
    rows = app.history_rows(fixture["title"])
    record = history(app, rows)
    require(
        not app.api("queue?pageSize=100")["totalRecords"], "unexpected client queue"
    )
    h.check_blocklist(app, fixture)
    require(not any((h.staging / category).iterdir()), "staging not cleaned")
    run.docker(
        "exec",
        bridge,
        "python3",
        "-c",
        """
import json, pathlib, sys
p=pathlib.Path('/state')
if json.loads((p/sys.argv[1]).read_text()) != {}:
    sys.exit(1)
""",
        journal,
    )
    stats = run.docker("exec", bridge, *CHECK, "--stats")
    counts(json.loads(stats.stdout), category)
    require(core_ready(app), "Core unavailable")
    return record, read_link(app, h.libraries / name, protocol, digest)


def exercise(root, images, name, protocol):
    print(f"{name} {protocol} · preparing isolated client", flush=True)
    title = "Synthetic.Series.S01E01" if name == "sonarr" else "Synthetic.Film.2020"
    fixture = {
        "app": name,
        "key": "direct",
        "title": title + ".720p.WEB-DL-GROUP",
        "protocol": protocol,
        "reject": False,
    }
    with tempfile.TemporaryDirectory(dir=root) as work, Resources() as resources:
        resources.network()
        h = run.Harness(Path(work), None, enforce=True)
        h.name = resources.name
        app = start_client(h, images, resources, name)
        print("Starting the private fixture and Core mount", flush=True)
        digest = fixture_source(h, images, resources, fixture)
        start_core(app)
        bridge = resources.start(
            "bridge",
            images["bridge"],
            (
                "--read-only",
                "--cap-drop=ALL",
                "--security-opt=no-new-privileges",
                "--user",
                USER,
                *run.mount(h.secret_dir, "/run/secrets", True),
                *run.mount(h.staging, run.STAGING),
                *run.mount(h.root / "state", "/state"),
                "-e",
                "BRIDGE_CLIENT_HISTORY=1",
                "-e",
                "FLODNI_USENET_ENABLED=1",
                "-e",
                "FLODNI_USENET_CONNECTIONS=4",
                "-e",
                "FLODNI_USENET_CATALOG_QUOTA_BYTES=134217728",
            ),
        )
        wait_bridge(bridge)
        app.configure(h.password, h.sab_key, h.release)
        h.release(fixture)
        app.grab(fixture, "episodeId=1" if name == "sonarr" else "movieId=1")
        h.release({})
        print("Checking import, cleanup, history and bytes", flush=True)
        run.wait(
            "import and cleanup",
            lambda: (
                h.cleaned(app, protocol)
                and "downloadFolderImported" in app.history(fixture["title"])
            ),
            timeout=150,
        )
        h.verify_history(app, fixture, 1)
        before = verify(h, app, bridge, fixture, digest)
        print("Restarting Core and Bridge", flush=True)
        run.docker("stop", bridge)
        status = run.docker("inspect", "-f", "{{.State.ExitCode}}", bridge)
        require(status.stdout.strip() == "0", "Bridge did not stop cleanly")
        stop_core(app)
        start_core(app)
        run.docker("start", bridge)
        wait_bridge(bridge)
        require(
            verify(h, app, bridge, fixture, digest) == before,
            "changed import after restart",
        )
    print(
        f"{name} {protocol} · verified before and after restart, cleaned up", flush=True
    )


def terminate(signum, _frame):
    # Repeated cancellation must not interrupt context unwinding.
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    raise SystemExit(128 + signum)


@contextlib.contextmanager
def cancellation():
    previous = signal.signal(signal.SIGTERM, terminate)
    try:
        yield
    finally:
        signal.signal(signal.SIGTERM, previous)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--run", action="store_true", required=True, help="start disposable containers"
    )
    parser.add_argument("--core", default="flodni:ci")
    parser.add_argument("--bridge", default="flodni-bridge:ci")
    parser.add_argument("--seeder", default="flodni-e2e-seeder:ci")
    args = parser.parse_args()
    with cancellation(), tempfile.TemporaryDirectory(prefix="flodni-chain-") as work:
        root = Path(work).resolve()
        config = root / "cli"
        config.mkdir()
        images = local_images(args, config)
        print("Preparing cached runtime and private seed helper", flush=True)
        prepare(root, images)
        for protocol in ("nzb", "torrent"):
            for name in run.DEFAULT_APPS:
                exercise(root, images, name, protocol)


def cli():
    try:
        main()
    except CheckFailed as error:
        sys.exit(str(error))
    except Exception:  # noqa: BLE001 - never echo subprocess or API data
        sys.exit("Mounted import check failed. Fixture output withheld.")


if __name__ == "__main__":
    cli()
