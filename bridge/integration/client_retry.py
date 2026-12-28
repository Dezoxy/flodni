"""Measure SAB retries using disposable clients. No production requests."""

import argparse
import contextlib
import hashlib
import io
import json
import os
import re
import signal
import sys
import tempfile
from collections import Counter
from pathlib import Path

if __package__:
    from . import retry_fixture, run
else:
    import retry_fixture
    import run

SCRIPT = "/app/retry_fixture.py"


def grab(app, release, search):
    try:
        app.grab(release, search)
    except RuntimeError as err:
        if not re.fullmatch(
            rf"{app.name} POST /api/v3/release: HTTP [45][0-9]{{2}}", str(err)
        ):
            raise
        return False
    return True


def evidence(case, release, events, start, success, history, stats, jobs):
    """Validate identities locally and return only bounded aggregate measurements."""
    check = run.require
    app = release["app"]
    category = app + "-usenet"
    digest = hashlib.sha256(run.nzb(release)).hexdigest()
    check(3 <= len(events) <= retry_fixture.LIMIT, "attempt count")
    check(len(jobs) == 1, "journal size")
    (uid,) = jobs
    job = jobs[uid]
    check(
        re.fullmatch("[0-9a-f]{32}", uid)
        and job["nzo_id"] == uid
        and job["category"] == category
        and job["digest"] == digest
        and job["status"] == "Completed",
        "original job",
    )
    end = start + retry_fixture.WINDOW * 10**9
    previous = events[0]["ns"]
    check(0 < previous <= start <= previous + 60 * 10**9, "initial time")
    manual = []
    attempts = []
    for i, event in enumerate(events):
        ns = event["ns"]
        check(type(ns) is int and previous <= ns <= end + 120 * 10**9, "timing")
        check(
            event["category"] == category and event["digest"] == digest,
            "changed upload",
        )
        result = case if not i else "accepted"
        expected = None if result in ("busy", "hint") else uid
        check(
            event.get("result") == result and event["uid"] == expected, "claim identity"
        )
        marker = event["manual"]
        check(type(marker) is int, "replay marker")
        if marker:
            check(i and ns >= end, "early replay")
            manual.append(marker)
            kind = "explicit"
        elif not i:
            kind = "initial"
        elif ns < start:
            kind = "before_window"
        elif ns < end:
            kind = "in_window"
        else:
            kind = "late"
        attempts.append({"kind": kind, "gap_ms": round((ns - previous) / 1e6, 3)})
        previous = ns
    check(manual == [1, 2], "replay count")
    busy = int(case != "lost")
    posts = len(events) - busy
    for field, expected in {
        "posts": posts,
        "jobs": 1,
        "staged": 1,
        "deduplicated_posts": posts - 1,
        "busy_uploads": busy,
    }.items():
        got = stats.get(field, 0)
        check(type(got) is int and got == expected, "Bridge counts")
    target = "episodeId" if app == "sonarr" else "movieId"
    grabs = [r for r in history if r["eventType"] == "grabbed"]
    check(
        len(grabs) <= 1
        and all(
            r["sourceTitle"] == release["title"]
            and r[target] == 1
            and r["downloadId"].lower() == uid
            for r in grabs
        ),
        "client identity",
    )
    check(not success or len(grabs) == 1, "missing client grab")
    client_attempts = len(events) - len(manual)
    phases = Counter(row["kind"] for row in attempts)
    # Dispatch is serialized. Only the initial busy refusal skips admission.
    origin = {
        "initial": "initial_client",
        "before_window": "automatic_retry",
        "in_window": "automatic_retry",
        "late": "late_client",
        "explicit": "explicit_replay",
    }[attempts[busy]["kind"]]
    return {
        "client": app,
        "fault": case,
        "window_seconds": retry_fixture.WINDOW,
        "client_attempts": client_attempts,
        "automatic_retries": phases["before_window"] + phases["in_window"],
        "late_attempts": phases["late"],
        "explicit_replays": len(manual),
        "attempts": attempts,
        # History precedes shutdown. A grab identifies the shared job but
        # cannot establish which client attempt produced it.
        "client_grabs_at_query": len(grabs),
        "retry_grab_match": "inconclusive" if client_attempts > 1 else "no_retry",
        "claims": 1,
        "claim_origin": origin,
        "duplicates": posts - 1,
    }


def local_only():
    run.require(run.APPS == run.DEFAULT_APPS, "pinned versions required")
    run.require(
        not (os.environ.get("BUILDX_BUILDER") or os.environ.get("BUILDKIT_HOST")),
        "external builder",
    )
    endpoint = os.environ.get("DOCKER_HOST")
    if not endpoint or os.environ.get("DOCKER_CONTEXT"):
        endpoint = run.docker(
            "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"
        ).stdout.strip()
    run.require(endpoint.startswith("unix:///"), "local Docker required")
    os.environ.pop("DOCKER_CONTEXT", None)
    os.environ["DOCKER_HOST"] = endpoint


class Retry(run.Harness):
    def __init__(self, root, cleanup, case):
        super().__init__(root, cleanup)
        self.case = case
        self.stage = "setup"
        self.cancelled = False

    def start(self, service, *options, alias=None):
        if self.cancelled:
            raise KeyboardInterrupt
        if service == "bridge":
            script = Path(__file__).with_name("retry_fixture.py").resolve()
            options = (
                *run.mount(script, SCRIPT, True),
                "--entrypoint",
                "python3",
                *options,
                "-B",
                SCRIPT,
                self.case,
            )
        super().start(service, "--log-driver=none", *options, alias=alias)

    def inspect_bridge(self, category):
        container = self.name + "-bridge"
        snapshot = json.loads(
            run.docker(
                "exec", container, "python3", "-B", "/app/flodni_bridge.py", "--stats"
            ).stdout
        )
        run.require(snapshot["status"] == "ok", "statistics unavailable")
        totals = Counter()
        for day in snapshot["days"].values():
            totals.update(day.get(category, {}))
        if not totals["staged"]:
            return None
        raw = run.docker(
            "exec",
            container,
            "sh",
            "-ec",
            "test ! -e /state/overflow && cat /state/attempts",
        ).stdout
        events = [json.loads(row) for row in raw.splitlines()]
        run.require(
            all(
                row["category"] in ("radarr-usenet", "sonarr-usenet") for row in events
            ),
            "unexpected attempt",
        )
        jobs = json.loads(
            run.docker("exec", container, "cat", "/state/usenet.json").stdout
        )
        return (
            [event for event in events if event["category"] == category],
            totals,
            {k: v for k, v in jobs.items() if v["category"] == category},
        )

    def exercise(self):
        apps = self.setup()
        summaries = []
        for app in apps.values():
            self.stage = "grab"
            if self.cancelled:
                raise KeyboardInterrupt
            category = app.name + "-usenet"
            title, search = (
                ("Synthetic.Series.S01E01.720p.WEB-DL-GROUP", "episodeId=1")
                if app.name == "sonarr"
                else ("Synthetic.Film.2020.720p.WEB-DL-GROUP", "movieId=1")
            )
            release = self.stage_release(
                "retry-" + app.name, app.name, "nzb", title, [title + ".mkv"], "blue"
            )
            self.release(release | {"pause_probe": True})
            success = grab(app, release, search)
            self.stage = "observation"
            start = int(
                run.docker(
                    "exec",
                    "-i",
                    self.name + "-bridge",
                    "python3",
                    "-B",
                    SCRIPT,
                    category,
                    body=run.nzb(release).decode(),
                ).stdout
            )
            self.stage = "client_history"
            history = app.api("history?pageSize=100")["records"]
            # Stop the client before releasing the probe. It cannot import
            # or remove the original job while we check the journal.
            run.docker("stop", app.container)
            self.stage = "bridge"
            (self.fixtures / ("resume-" + app.name)).touch()
            events, totals, jobs = run.wait(
                "completed job",
                lambda category=category: self.inspect_bridge(category),
                timeout=30,
            )
            self.stage = "evidence"
            summaries.append(
                evidence(
                    self.case, release, events, start, success, history, totals, jobs
                )
            )
        return summaries


def failure(stage, case):
    # Docker diagnostics and client exceptions can contain private text.
    if stage not in (
        "setup",
        "grab",
        "observation",
        "client_history",
        "bridge",
        "evidence",
        "cleanup",
        "cancelled",
    ):
        stage = "unknown"
    print(json.dumps({"failed": stage, "case": case}))
    return 1


def main():
    stack = None
    cancelled = False

    def terminate(_signum, _frame):
        nonlocal cancelled
        if cancelled:
            return
        cancelled = True
        if stack is None or stack.stage == "cleanup":
            return
        if stack.stage == "setup":
            # Let setup register cleanup callbacks for resources being created.
            stack.cancelled = True
            return
        raise KeyboardInterrupt

    previous = signal.signal(signal.SIGTERM, terminate)
    try:
        local_only()
        for case in retry_fixture.CASES:
            failed = None
            with (
                contextlib.redirect_stdout(io.StringIO()),
                tempfile.TemporaryDirectory(prefix="flodni-retry-") as root,
                contextlib.ExitStack() as cleanup,
            ):
                stack = Retry(Path(root).resolve(), cleanup, case)
                try:
                    if cancelled:
                        raise KeyboardInterrupt
                    summaries = stack.exercise()
                except (Exception, KeyboardInterrupt):  # noqa: BLE001 - fixed labels only
                    failed = stack.stage
                finally:
                    # Keep teardown failures visible even during cancellation.
                    stack.stage = "cleanup"
            if cancelled:
                return failure("cancelled", case)
            if failed is not None:
                return failure(failed, case)
            print(json.dumps(summaries), flush=True)
            stack = None
    except (Exception, KeyboardInterrupt):  # noqa: BLE001 - never echo client data
        return failure(stack.stage if stack else "setup", case if stack else None)
    finally:
        signal.signal(signal.SIGTERM, previous)
    return int(cancelled)


if __name__ == "__main__":
    argparse.ArgumentParser(description=__doc__).parse_args()
    sys.exit(main())
