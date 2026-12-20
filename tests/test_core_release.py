"""Exercise the actual Core release scripts offline, with throwaway Git objects."""

import os
import re
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path

WORKFLOW = (
    Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml"
).read_text()
IMAGE = "ghcr.io/dezoxy/flodni-core"
TAG = "core-v2026.12.0"


def script(step):
    """Extract one literal run block without adding a YAML test dependency."""
    block = WORKFLOW.split(f"      - name: {step}\n", 1)[1]
    body = block.split("        run: |\n", 1)[1]
    return textwrap.dedent(re.split(r"\n {0,9}\S", body, maxsplit=1)[0])


class CoreRelease(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.env = {
            "PATH": os.environ["PATH"],
            "HOME": tmp.name,
            "GIT_CONFIG_NOSYSTEM": "1",
            "GITHUB_OUTPUT": str(self.root / "output"),
        }

    def run_local(self, *args, check=False, **kwargs):
        return subprocess.run(
            args,
            check=check,
            cwd=self.root,
            env=self.env,
            capture_output=True,
            text=True,
            **kwargs,
        )

    def git(self, *args, **kwargs):
        return self.run_local("git", *args, check=True, **kwargs).stdout.strip()

    def test_namespace_and_gates(self):
        self.assertIn('    tags: ["core-v*"]', WORKFLOW)
        self.assertIn(f"  IMAGE: {IMAGE}\n", WORKFLOW)
        self.assertNotIn("refs/tags/v", WORKFLOW)
        self.assertNotIn("type=sha", WORKFLOW)
        self.assertIn("org.opencontainers.image.title=Flodni Core", WORKFLOW)
        self.assertIn(
            "APP_VERSION=${{ needs.release-check.outputs.version }}", WORKFLOW
        )
        publish = WORKFLOW.split("\n  publish:\n")[1]
        self.assertIn(
            "needs: [release-check, build-test, workflow-lint, dependency-scan, image-build, image, e2e-result]",
            publish,
        )
        self.assertIn("needs: [release-check, publish]", publish)
        self.assertIn(" --latest\n", publish)
        self.assertLess(
            publish.index("verify_provenance --bundle-from-oci"),
            publish.index("imagetools create"),
        )

    def test_calendar_and_annotation(self):
        self.git("init", "-q")
        self.git("config", "user.name", "Fixture")
        self.git("config", "user.email", "fixture@example.invalid")
        tree = self.git("mktree", input="")
        main = self.git("commit-tree", tree, "-m", "main")
        other = self.git("commit-tree", tree, "-m", "other")
        self.git("update-ref", "HEAD", main)
        self.git("update-ref", "refs/remotes/origin/main", main)
        self.env["GITHUB_SHA"] = main

        def validate(
            tag, annotation="Title\n\nBreaking: none", commit=main, valid=False
        ):
            with self.subTest(tag=tag):
                flags = ["-m", annotation] if annotation else []
                self.git("tag", *flags, tag, commit)
                ref = "refs/tags/" + tag
                self.env.update(GITHUB_REF=ref, GITHUB_REF_NAME=tag)
                result = self.run_local(
                    "bash", "-c", script("Validate release tag and source")
                )
                if valid:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(
                        (self.root / "output").read_text().splitlines()[-2:],
                        [
                            "version=" + tag.removeprefix("core-"),
                            "tag-object=" + self.git("rev-parse", ref),
                        ],
                    )
                else:
                    self.assertNotEqual(result.returncode, 0)

        validate(TAG, valid=True)
        validate("core-v2027.1.1234567890", valid=True)
        for tag in (
            "v2026.12.0",
            "bridge-v2026.12.0",
            "dashboard-v2026.12.0",
            "core-v2026.0.1",
            "core-v2026.13.1",
            "core-v2026.01.1",
            "core-v2026.1.01",
            "core-v2026.1.1-rc",
            "core-v2026.1.10000000000",
        ):
            validate(tag)
        validate("core-v2026.12.1", annotation=None)
        validate("core-v2026.12.2", annotation="Breaking: only in the title")
        validate("core-v2026.12.3", annotation="Title\n\nBreaking: ")
        validate("core-v2026.12.4", commit=other)
        self.env["GITHUB_SHA"] = other
        validate("core-v2026.12.6")
        self.git("update-ref", "HEAD", other)
        validate("core-v2026.12.5", commit=other)

    def test_release_uses_validated_tag(self):
        self.env.update(
            IMAGE=IMAGE,
            TAG=TAG,
            GITHUB_SHA="c" * 40,
            TAG_OBJECT="b" * 40,
            REPO="dezoxy/flodni",
            DIGEST="sha256:" + "a" * 64,
        )
        mock = r"""
        gh() {
          case "$1 $2" in
            "api repos/$REPO/git/ref/tags/$TAG") echo "$LIVE_TAG" ;;
            "api repos/$REPO/git/tags/$TAG_OBJECT") printf 'Flodni Core\n\nBreaking: none\n' ;;
            "release view") return 1 ;;
            "release create") echo "$*" > created ;;
            *) return 2 ;;
          esac
        }
        """
        command = mock + script("Create or update the release from the tag message")
        self.env["LIVE_TAG"] = "moved"
        self.assertNotEqual(self.run_local("bash", "-c", command).returncode, 0)
        self.assertFalse((self.root / "created").exists())
        self.env["LIVE_TAG"] = self.env["TAG_OBJECT"]
        self.run_local("bash", "-c", command, check=True)
        self.assertIn(f"release create {TAG}", (self.root / "created").read_text())
        notes = (self.root / "notes.md").read_text()
        self.assertIn(f"{IMAGE}@{self.env['DIGEST']}", notes)
        self.assertIn(f"--source-ref refs/tags/{TAG}", notes)
        self.assertIn("Breaking: none", notes)

    def test_promotion_fails_closed(self):
        self.env.update(
            IMAGE=IMAGE,
            GITHUB_REF_NAME=TAG,
            DIGEST="sha256:" + "a" * 64,
            TAG_OBJECT="b" * 40,
            GITHUB_REPOSITORY="dezoxy/flodni",
        )
        mock = """
        gh() { echo "$LIVE_TAG"; }
        docker() {
          case "$3" in
            inspect)
              test "${!#}" = "$IMAGE:$GITHUB_REF_NAME" || return 2
              if [ -f created ] || [ "$MODE" = same ]; then echo "$DIGEST"
              elif [ "$MODE" = conflict ]; then echo "sha256:other"
              elif [ "$MODE" = missing ]; then echo "ERROR: ${!#}: not found" >&2; return 1
              else echo "registry unavailable" >&2; return 1; fi ;;
            create) echo "$*" >> created ;;
            *) return 2 ;;
          esac
        }
        """
        for mode in ("error", "conflict", "same", "moved", "missing"):
            with self.subTest(mode=mode):
                self.env.update(
                    MODE="same" if mode == "moved" else mode,
                    LIVE_TAG="moved" if mode == "moved" else self.env["TAG_OBJECT"],
                )
                run = self.run_local(
                    "bash", "-c", mock + script("Tag the verified digest")
                )
                self.assertEqual(
                    run.returncode == 0, mode in ("same", "missing"), run.stderr
                )
                if mode != "missing":
                    self.assertFalse((self.root / "created").exists())
        self.assertEqual(
            (self.root / "created").read_text().strip(),
            f"buildx imagetools create --prefer-index=false -t {IMAGE}:{TAG} {IMAGE}@{self.env['DIGEST']}",
        )
