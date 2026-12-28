"""Loopback fault injection and offline retry evidence checks."""

import hashlib
import http.client
import json
import signal
import time
from io import BytesIO, StringIO
from types import SimpleNamespace
from unittest.mock import Mock, patch

from test_bridge import LocalBridgeTest

from bridge.integration import client_retry as replay
from bridge.integration import retry_fixture as fixture
from bridge.integration import upstream


class ClientRetryTest(LocalBridgeTest):
    def setUp(self):
        super().setUp()
        self.release = {"app": "sonarr", "title": "Synthetic"}
        self.data = upstream.nzb(self.release)
        self.digest = hashlib.sha256(self.data).hexdigest()
        self.category = "sonarr-usenet"

    def start(self, case):
        b = self.bridge
        (b.LINK_ROOT / self.category).mkdir(parents=True)
        b.Bridge.usenet = b.Usenet("synthetic")
        b.usenet_ready = lambda: True
        b.submit_nzb = lambda data: {
            "id": self.digest,
            "files": [{"path": f"usenet/{self.digest}/video.mkv", "size": 1}],
        }
        address = self.serve(fixture.instrument(b, case)).removeprefix("http://")
        self.client = http.client.HTTPConnection(address, timeout=3)
        self.addCleanup(self.client.close)

    def send(self, explicit=0):
        fixture.post(self.client, "synthetic", self.category, self.data, explicit)
        response = self.client.getresponse()
        return response.status, response.getheader("Retry-After"), response.read()

    def events(self, expected):
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            # A response can arrive before the first dispatch's finally block.
            try:
                lines = (self.root / "attempts").read_text().splitlines()
            except FileNotFoundError:
                lines = []
            snapshot = self.bridge.Bridge.usenet.activity.snapshot()
            if len(lines) == expected and snapshot and not snapshot["slots_active"]:
                return [json.loads(row) for row in lines]
            time.sleep(0.01)
        self.fail("attempts or worker did not settle")

    def busy(self, case, hint):
        self.start(case)
        self.assertEqual(self.send(), (503, hint, b"busy"))
        news = self.bridge.Bridge.usenet
        self.assertFalse(news.jobs)
        self.assertEqual(news.activity.snapshot()["upload_busy"], 1)
        first = self.send(1)
        self.assertEqual(first[:2], (200, None))
        self.assertEqual(self.send(2), first)
        self.assertEqual(len(news.jobs), 1)
        self.assertEqual(
            [e["result"] for e in self.events(3)], [case, "accepted", "accepted"]
        )

    def test_busy_without_header(self):
        self.busy("busy", None)

    def test_busy_with_header(self):
        self.busy("hint", "5")

    def test_rejected_uploads_leave_the_first_fault_untouched(self):
        self.start("hint")
        bridge = self.bridge
        uploads = bridge.Bridge.usenet.uploads
        with (
            patch.object(bridge, "parse_form", wraps=bridge.parse_form) as parse,
            patch.object(uploads, "acquire", wraps=uploads.acquire) as acquire,
        ):
            for key in ("", "wrong"):
                with self.subTest(key_present=bool(key)):
                    # The normal query parser drops blank values.
                    fixture.post(self.client, key, self.category, self.data, 0)
                    response = self.client.getresponse()
                    self.assertEqual(
                        (response.status, response.read()), (403, b"Forbidden")
                    )
            with patch.object(bridge.Bridge, "usenet", None):
                for enabled, expected in ((False, 404), (True, 503)):
                    with (
                        self.subTest(enabled=enabled),
                        patch.object(bridge, "usenet_enabled", return_value=enabled),
                    ):
                        status, hint, _ = self.send()
                        self.assertEqual((status, hint), (expected, None))
            self.assertEqual(parse.call_count, 0)
            acquire.assert_not_called()
            self.assertFalse((self.root / "attempts").exists())
        self.assertEqual(self.send(), (503, "5", b"busy"))
        self.assertEqual(self.events(1)[0]["result"], "hint")

    def test_events_wait_for_first_file_creation(self):
        self.start("busy")
        with patch.object(
            type(self.root),
            "read_text",
            side_effect=[FileNotFoundError, '{"result":"busy"}\n'],
        ):
            self.assertEqual(self.events(1), [{"result": "busy"}])

    def test_failed_busy_write_does_not_count_as_delivered(self):
        bridge = self.bridge
        bridge.usenet_ready = lambda: True
        client = Mock()
        fixture.post(client, "synthetic", self.category, self.data, 0)
        _, _, body, headers = client.request.call_args.args
        for case in ("busy", "hint"):
            with self.subTest(case=case):
                handler = object.__new__(fixture.instrument(bridge, case))
                handler.usenet = bridge.Usenet("synthetic")
                handler.connection = Mock()
                handler.rfile = BytesIO(body)
                handler.headers = headers | {"Content-Length": str(len(body))}
                handler.send_response = Mock()
                handler.send_header = Mock()
                handler.end_headers = Mock()
                handler.wfile = Mock()
                handler.wfile.write.side_effect = BrokenPipeError
                with self.assertRaises(BrokenPipeError):
                    handler.sab(
                        "POST",
                        {
                            "mode": "addfile",
                            "cat": self.category,
                            "apikey": "synthetic",
                        },
                    )
                handler.send_response.assert_called_once_with(503)
                handler.wfile.write.assert_called_once_with(b"busy")
                event = json.loads(
                    (self.root / "attempts").read_text().splitlines()[-1]
                )
                self.assertNotIn("result", event)

    def test_lost_reply_after_durable_commit(self):
        self.start("lost")
        with self.assertRaises(http.client.RemoteDisconnected):
            self.send()
        news = self.bridge.Bridge.usenet
        (uid,) = news.load_jobs()
        self.assertEqual(self.events(1)[0]["uid"], uid)
        for manual in (0, 1, 2):
            self.assertEqual(json.loads(self.send(manual)[2])["nzo_ids"], [uid])
        self.assertEqual([e["manual"] for e in self.events(4)], [0, 0, 1, 2])
        self.assertTrue(all(e["digest"] == self.digest for e in self.events(4)))
        self.assertEqual(list(news.load_jobs()), [uid])

    def test_evidence_and_boundaries(self):
        uid = "a" * 32
        events = [
            {
                "category": self.category,
                "digest": self.digest,
                "uid": uid,
                "manual": manual,
                "result": "lost" if i == 0 else "accepted",
                "ns": sec * 10**9,
            }
            for i, (sec, manual) in enumerate(
                ((1, 0), (2, 0), (3, 0), (13, 0), (14, 1), (15, 2))
            )
        ]
        rows = [
            {
                "eventType": "grabbed",
                "sourceTitle": "Synthetic",
                "downloadId": uid.upper(),
                "episodeId": 1,
            }
        ]
        counts = {"posts": 6, "jobs": 1, "staged": 1, "deduplicated_posts": 5}
        jobs = {
            uid: {
                "category": self.category,
                "digest": self.digest,
                "status": "Completed",
                "nzo_id": uid,
            }
        }

        def check(trace=events, history=rows, stats=counts, journal=jobs, success=True):
            return replay.evidence(
                "lost", self.release, trace, 3 * 10**9, success, history, stats, journal
            )

        result = check()
        self.assertEqual(result["claim_origin"], "initial_client")
        self.assertEqual(result["client_grabs_at_query"], 1)
        self.assertEqual(result["retry_grab_match"], "inconclusive")
        for sec, origin in (
            (2, "automatic_retry"),
            (3, "automatic_retry"),
            (13, "late_client"),
        ):
            trace = [
                events[0] | {"result": "busy", "uid": None},
                events[1] | {"ns": sec * 10**9},
                *events[-2:],
            ]
            stats = counts | {"busy_uploads": 1, "posts": 3, "deduplicated_posts": 2}
            summary = replay.evidence(
                "busy", self.release, trace, 3 * 10**9, False, [], stats, jobs
            )
            self.assertEqual(summary["claim_origin"], origin)
            self.assertEqual(summary["client_grabs_at_query"], 0)
            self.assertEqual(summary["retry_grab_match"], "inconclusive")

        self.assertEqual(
            [e["kind"] for e in result["attempts"]],
            ["initial", "before_window", "in_window", "late", "explicit", "explicit"],
        )
        self.assertEqual(result["attempts"][3]["gap_ms"], 10000)
        self.assertEqual(result["automatic_retries"], 2)
        self.assertEqual(result["late_attempts"], 1)
        self.assertEqual(result["explicit_replays"], 2)
        self.assertEqual(result["client_attempts"], 4)
        self.assertNotIn(uid, json.dumps(result))
        self.assertNotIn("Synthetic", json.dumps(result))
        for change in (
            {"uid": "b" * 32},
            {"digest": "d" * 64},
            {"result": "accepted"},
            {"manual": 1},
            {"ns": 0},
        ):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                check([events[0] | change, *events[1:]])
        for options in (
            {"trace": events[:-1]},
            {"trace": events + events[-1:]},
            {"history": []},
            {"history": [rows[0] | {"episodeId": 2}]},
            {"trace": [*events[:-1], events[-1] | {"digest": "b" * 64}]},
            {"history": [rows[0] | {"downloadId": "c" * 32}]},
            {"success": False, "history": [rows[0] | {"downloadId": "c" * 32}]},
            {"success": False, "history": rows * 2},
            {"stats": counts | {"jobs": 2}},
            {"stats": counts | {"deduplicated_posts": 4}},
            {"journal": {}},
            {"journal": {uid: jobs[uid] | {"status": "Failed"}}},
        ):
            with self.subTest(options=options), self.assertRaises(RuntimeError):
                check(**options)
        self.assertEqual(check(success=False, history=[])["client_grabs_at_query"], 0)

    def test_unrelated_grab_failure_does_not_count_as_response(self):
        with (
            patch.object(
                replay.run.Arr, "grab", side_effect=RuntimeError("connection error")
            ),
            self.assertRaises(RuntimeError),
        ):
            replay.grab(
                replay.run.Arr("test", "sonarr", self.root),
                self.release,
                "episodeId=1",
            )

    def test_scoped_launcher_rejects_remote_or_unpinned_clients(self):
        for env in (
            {"DOCKER_HOST": "tcp://example.invalid"},
            {"BUILDX_BUILDER": "other"},
            {"BUILDKIT_HOST": "tcp://example.invalid"},
        ):
            with (
                patch.dict(replay.os.environ, env, clear=True),
                patch.object(replay.run, "docker") as command,
                self.assertRaises(RuntimeError),
            ):
                replay.local_only()
            command.assert_not_called()
        with (
            patch.dict(replay.os.environ, {}, clear=True),
            patch.object(replay.run, "docker") as command,
        ):
            command.return_value.stdout = "ssh://example.invalid"
            with self.assertRaises(RuntimeError):
                replay.local_only()
            command.return_value.stdout = "unix:///var/run/docker.sock"
            replay.local_only()
            self.assertEqual(
                replay.os.environ["DOCKER_HOST"], command.return_value.stdout
            )
            with patch.object(replay.run, "APPS", {}), self.assertRaises(RuntimeError):
                replay.local_only()

    def test_optional_entrypoint_only_wraps_bridge(self):
        stack = replay.Retry(self.root, None, "lost")
        with patch.object(replay.run.Harness, "start") as launch:
            stack.start("bridge", "--read-only", stack.image, alias="bridge")
            self.assertIn("--entrypoint", launch.call_args.args)
            self.assertEqual(
                launch.call_args.args[-4:], (stack.image, "-B", replay.SCRIPT, "lost")
            )
            stack.start("sonarr", "unchanged", alias="sonarr")
            launch.assert_called_with(
                "sonarr", "--log-driver=none", "unchanged", alias="sonarr"
            )

    def test_probe_release_is_scoped_and_bounded(self):
        with patch.object(upstream, "FIXTURES", self.root):
            self.assertFalse(upstream.probe_released("sonarr", timeout=0))
            (self.root / "resume-sonarr").touch()
            self.assertTrue(upstream.probe_released("sonarr", timeout=1))
            self.assertFalse(upstream.probe_released("radarr", timeout=0))

    def test_failure_is_sanitized(self):
        with (
            patch.object(replay, "local_only"),
            patch.object(replay, "Retry") as stack,
            patch("builtins.print") as output,
        ):
            stack.return_value.stage = "sensitive"
            stack.return_value.exercise.side_effect = RuntimeError("sensitive")
            self.assertEqual(replay.main(), 1)
            self.assertNotIn("sensitive", str(output.call_args))

    def test_explicit_replays_require_matching_real_response_ids(self):
        client = Mock()
        response = client.getresponse.return_value
        response.status = 200
        response.read.side_effect = [
            json.dumps({"status": True, "nzo_ids": [uid * 32]}).encode()
            for uid in ("a", "b")
        ]
        with (
            patch.object(
                fixture.sys, "stdin", SimpleNamespace(buffer=BytesIO(self.data))
            ),
            patch.object(fixture.http.client, "HTTPConnection", return_value=client),
            patch.object(fixture.time, "sleep"),
            self.assertRaises(RuntimeError),
        ):
            fixture.replay(Mock(), self.category)

    def test_success_restores_sigterm_and_prints_each_clean_case(self):
        previous = signal.getsignal(signal.SIGTERM)
        finished = []

        def setup(_root, cleanup, case):
            cleanup.callback(finished.append, case)
            return Mock(stage="evidence", exercise=Mock(return_value=[case]))

        output = StringIO()
        with (
            patch.object(replay, "local_only"),
            patch.object(replay, "Retry", side_effect=setup),
            patch.object(replay.sys, "stdout", output),
        ):
            self.assertEqual(replay.main(), 0)
        self.assertIs(signal.getsignal(signal.SIGTERM), previous)
        self.assertEqual(finished, list(fixture.CASES))
        self.assertEqual(
            [json.loads(row) for row in output.getvalue().splitlines()],
            [[case] for case in fixture.CASES],
        )

    def test_sigterm_stops_exercise_and_protects_teardown(self):
        for during in ("observation", "cleanup"):
            for fail in (False, True):
                with self.subTest(during=during, fail=fail):
                    self.check_termination(during, fail)

    def check_termination(self, during, fail):
        # Invoke only the handler installed by the CLI. Never send a process
        # signal to the test runner or call an inherited handler.
        previous = signal.getsignal(signal.SIGTERM)
        actions = []
        roots = []

        def terminate():
            handler = signal.getsignal(signal.SIGTERM)
            if handler != previous and callable(handler):
                handler(signal.SIGTERM, None)

        def finish():
            actions.append("cleanup")
            terminate()
            terminate()
            actions.append("finished")
            if fail:
                raise RuntimeError("private diagnostic")

        def exercise():
            actions.append("observation")
            if during == "observation":
                terminate()
                actions.append("continued")
            return [{"private": 1}]

        def setup(root, cleanup, _case):
            roots.append(root)
            cleanup.callback(actions.append, "last")
            cleanup.callback(finish)
            return Mock(stage="observation", exercise=exercise)

        output, errors = StringIO(), StringIO()
        with (
            patch.object(replay, "local_only"),
            patch.object(replay, "Retry", side_effect=setup),
            patch.object(replay.sys, "stdout", output),
            patch.object(replay.sys, "stderr", errors),
        ):
            self.assertNotEqual(replay.main(), 0)
        self.assertIs(signal.getsignal(signal.SIGTERM), previous)
        self.assertEqual(len(roots), 1)
        self.assertFalse(roots[0].exists())
        self.assertEqual(actions, ["observation", "cleanup", "finished", "last"])
        self.assertEqual(errors.getvalue(), "")
        self.assertEqual(
            json.loads(output.getvalue()),
            {
                "failed": "cleanup" if fail else "cancelled",
                "case": fixture.CASES[0],
            },
        )

    def test_sigterm_during_setup_allows_cleanup_registration(self):
        previous = signal.getsignal(signal.SIGTERM)
        actions = []

        def setup(stack):
            handler = signal.getsignal(signal.SIGTERM)
            if handler != previous and callable(handler):
                handler(signal.SIGTERM, None)
            stack.cleanup.callback(actions.append, "cleaned")
            return {"sonarr": SimpleNamespace(name="sonarr")}

        with (
            patch.object(replay, "local_only"),
            patch.object(replay.Retry, "setup", setup),
            patch.object(
                replay.Retry, "stage_release", side_effect=RuntimeError("private")
            ) as release,
            patch("builtins.print") as output,
        ):
            self.assertNotEqual(replay.main(), 0)
        self.assertIs(signal.getsignal(signal.SIGTERM), previous)
        self.assertEqual(actions, ["cleaned"])
        release.assert_not_called()
        self.assertEqual(json.loads(output.call_args.args[0])["failed"], "cancelled")

    def test_cleanup_error_prevents_success_output(self):
        def fail():
            raise OSError("private")

        def setup(root, cleanup, case):
            cleanup.callback(fail)
            return Mock(stage="cleanup", exercise=Mock(return_value=[{"private": 1}]))

        with (
            patch.object(replay, "local_only"),
            patch.object(replay, "Retry", side_effect=setup),
            patch("builtins.print") as output,
        ):
            self.assertEqual(replay.main(), 1)
            self.assertEqual(json.loads(output.call_args.args[0])["failed"], "cleanup")
            self.assertNotIn("private", str(output.call_args))

    def test_no_automatic_retry_keeps_busy_and_duplicate_counts_distinct(self):
        report = self.hint_report(retry_on_stop=False)
        self.assertEqual(report["client_attempts"], 1)
        self.assertEqual(report["duplicates"], 1)
        self.assertEqual(report["retry_grab_match"], "no_retry")

    def test_accepted_retry_during_stop_cannot_prove_final_grab_count(self):
        report = self.hint_report(retry_on_stop=True)
        self.assertEqual(report["client_attempts"], 2)
        self.assertEqual(report["late_attempts"], 1)
        self.assertEqual(report["attempts"][-1]["kind"], "late")
        self.assertEqual(report["duplicates"], 2)
        self.assertEqual(report["retry_grab_match"], "inconclusive")

    def hint_report(self, *, retry_on_stop):
        stack = replay.Retry(self.root, None, "hint")
        app = replay.run.Arr("test", "sonarr", self.root)
        digest = self.digest
        uid = "a" * 32
        events = [
            {
                "category": self.category,
                "digest": digest,
                "uid": uid if i else None,
                "manual": i,
                "ns": (12 + i if i else 1) * 10**9,
                "result": "accepted" if i else "hint",
            }
            for i in range(3)
        ]
        journal = {
            uid: {
                "digest": digest,
                "category": self.category,
                "nzo_id": uid,
                "status": "Completed",
            }
        }
        days = {
            "one": {self.category: {"busy_uploads": 1, "jobs": 1, "posts": 1}},
            "two": {self.category: {"posts": 1, "deduplicated_posts": 1, "staged": 1}},
        }

        def outputs():
            yield Mock(stdout="2000000000")
            history.assert_called_once_with("history?pageSize=100")
            if retry_on_stop:
                # The client retries the original NZB after the history query.
                events.append(events[-1] | {"manual": 0, "ns": 15 * 10**9})
                days["two"][self.category].update(posts=2, deduplicated_posts=2)
            yield Mock(stdout="")
            yield Mock(stdout=json.dumps({"status": "ok", "days": days}))
            yield Mock(stdout="\n".join(map(json.dumps, events)))
            yield Mock(stdout=json.dumps(journal))

        with (
            patch.object(stack, "setup", return_value={"sonarr": app}),
            patch.object(stack, "stage_release", return_value=self.release),
            patch.object(
                app,
                "grab",
                side_effect=RuntimeError("sonarr POST /api/v3/release: HTTP 500"),
            ),
            patch.object(app, "api", return_value={"records": []}) as history,
            patch.object(replay.run, "docker", side_effect=outputs()) as cmd,
        ):
            (report,) = stack.exercise()
        self.assertEqual(cmd.call_args_list[0].kwargs["body"].encode(), self.data)
        self.assertEqual(report["automatic_retries"], 0)
        self.assertEqual(report["claims"], 1)
        self.assertEqual(report["claim_origin"], "explicit_replay")
        self.assertEqual(cmd.call_args_list[1].args, ("stop", app.container))
        self.assertEqual(report["client_grabs_at_query"], 0)
        self.assertNotIn("client_grabs", report)
        self.assertEqual(report["explicit_replays"], 2)
        return report
