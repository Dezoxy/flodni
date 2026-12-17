"""Check the shared NZB reason-header vocabulary without loading either service."""

import ast
import re
import unittest
from http import HTTPStatus
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
TRANSIENT_REASONS = {"article_invalid", "article_unconfirmed"}


class ReasonContractChecks(unittest.TestCase):
    def test_nzb_header_reasons_match_bridge_mapping(self):
        declarations = ROOT / "internal/usenet/rejection.go"
        daemon = ROOT / "internal/daemon/usenet.go"
        if not any(path.exists() for path in (declarations, daemon, ROOT / "go.mod")):
            self.skipTest("Flodni Go sources are absent from this bridge checkout")

        library_codes = self.library_codes(declarations.read_text(encoding="utf-8"))
        upload_codes = self.upload_codes(daemon.read_text(encoding="utf-8"))
        all_go_codes = [*library_codes, *(code for code, _ in upload_codes)]
        self.assertEqual(
            len(all_go_codes), len(set(all_go_codes)), "duplicate Go reason"
        )
        self.assertLessEqual(TRANSIENT_REASONS, set(library_codes))

        bridge_codes = self.bridge_codes()
        self.assertEqual(set(bridge_codes) | TRANSIENT_REASONS, set(all_go_codes))
        self.assertFalse(TRANSIENT_REASONS.intersection(bridge_codes))
        for code, status in upload_codes:
            self.assertEqual(bridge_codes[code], status, code)

    def library_codes(self, source):
        block = re.search(r"(?ms)^type Reason string\s+const \(\n(.*?)^\)", source)
        self.assertIsNotNone(block, "expected the canonical Go Reason constant block")
        codes = []
        for line in block[1].splitlines():
            declaration = line.partition("//")[0].strip()
            if declaration:
                match = re.fullmatch(
                    r'\w+\s+Reason\s*=\s*"([a-z][a-z0-9_]*)"', declaration
                )
                self.assertIsNotNone(
                    match, f"unrecognized Go Reason declaration: {line}"
                )
                codes.append(match[1])
        self.assertTrue(codes, "no Go Reason constants found")
        return codes

    def upload_codes(self, source):
        self.assertRegex(source, r'(?m)^const nzbReasonHeader = "X-Flodni-NZB-Reason"$')
        self.assertIn("w.Header().Set(nzbReasonHeader, string(reason))", source)
        admission = re.search(r"(?ms)^func newNZBHandler\(.*?(?=^func |\Z)", source)
        self.assertIsNotNone(admission, "expected the daemon NZB admission handler")
        self.assertIn("setNZBReason(w, err)", admission[0])
        header_setter = r"\.Set\(\s*nzbReasonHeader\s*,"
        reasons_with_status = re.findall(
            header_setter
            + r'\s*"([a-z][a-z0-9_]*)"\s*\)\s*'
            + r'http\.Error\(w, "[^"\n]*", http\.(Status\w+)\)',
            admission[0],
        )
        self.assertTrue(reasons_with_status, "no fixed daemon reason headers found")
        self.assertEqual(
            len(re.findall(header_setter, source)),
            len(reasons_with_status) + 1,
            "expected one library reason setter and an immediate HTTP error after each literal setter",
        )
        statuses = {
            "StatusBadRequest": HTTPStatus.BAD_REQUEST,
            "StatusRequestEntityTooLarge": HTTPStatus.REQUEST_ENTITY_TOO_LARGE,
        }
        return [(code, statuses[status]) for code, status in reasons_with_status]

    def bridge_codes(self):
        bridge = ROOT / "bridge/flodni_bridge.py"
        tree = ast.parse(bridge.read_text(encoding="utf-8"))
        (mapping,) = (
            node.value
            for node in tree.body
            if isinstance(node, ast.Assign)
            and any(
                isinstance(target, ast.Name) and target.id == "NZB_REJECTIONS"
                for target in node.targets
            )
        )
        # Inspect the literals before evaluation can discard repeated dict keys.
        for node in ast.walk(mapping):
            if isinstance(node, ast.Dict):
                keys = [ast.literal_eval(key) for key in node.keys]
                self.assertEqual(
                    len(keys), len(set(keys)), "duplicate bridge dictionary key"
                )
        codes = {}
        for status, (_, reasons) in ast.literal_eval(mapping).items():
            for code in reasons:
                self.assertNotIn(
                    code, codes, "bridge reason assigned to multiple statuses"
                )
                codes[code] = status
        return codes
