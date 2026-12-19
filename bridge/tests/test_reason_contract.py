"""Check the shared NZB reason-header vocabulary without loading either service."""

import ast
import re
import unittest
from http import HTTPStatus
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
TRANSIENT_REASONS = {"article_invalid", "article_unconfirmed"}


class ReasonContractChecks(unittest.TestCase):
    def setUp(self):
        declarations = ROOT / "internal/usenet/rejection.go"
        daemon = ROOT / "internal/daemon/usenet.go"
        if not any(path.exists() for path in (declarations, daemon, ROOT / "go.mod")):
            self.skipTest("Flodni Go sources are absent from this bridge checkout")
        self.declarations = declarations.read_text(encoding="utf-8")
        self.daemon = daemon.read_text(encoding="utf-8")
        self.bridge = (ROOT / "bridge/flodni_bridge.py").read_text(encoding="utf-8")

    def test_nzb_header_reasons_match_bridge_mapping(self):
        library_codes = self.library_codes("Reason")
        upload_codes = self.upload_codes(self.daemon)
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

    def test_nzb_detail_header_matches_bridge_mapping(self):
        self.assertIn(
            'w.Header().Set("X-Flodni-NZB-Detail", detail)',
            self.daemon,
        )
        self.assertIn(
            'reply.headers.get_all("X-Flodni-NZB-Detail", [])',
            self.bridge,
        )
        codes = self.library_codes("rejectionDetail")
        details = self.bridge_mapping("NZB_DETAILS")
        self.assertEqual(set(details), {"archive_header", "nzb_no_supported_video"})
        self.assertEqual(len(codes), len(set(codes)), "duplicate Go detail")
        self.assertCountEqual(
            codes, [code for group in details.values() for code in group]
        )

    def library_codes(self, code_type):
        block = re.search(
            rf"(?ms)^type {code_type} string\s+const \(\n(.*?)^\)", self.declarations
        )
        self.assertIsNotNone(
            block, f"expected the canonical Go {code_type} constant block"
        )
        codes = []
        for line in block[1].splitlines():
            declaration = line.partition("//")[0].strip()
            if declaration:
                match = re.fullmatch(
                    rf'\w+\s+{code_type}\s*=\s*"([a-z][a-z0-9_]*)"', declaration
                )
                self.assertIsNotNone(
                    match, f"unrecognized Go {code_type} declaration: {line}"
                )
                codes.append(match[1])
        self.assertTrue(codes, f"no Go {code_type} constants found")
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

    def bridge_mapping(self, name):
        tree = ast.parse(self.bridge)
        (mapping,) = (
            node.value
            for node in tree.body
            if isinstance(node, ast.Assign)
            and any(
                isinstance(target, ast.Name) and target.id == name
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
        return ast.literal_eval(mapping)

    def bridge_codes(self):
        codes = {}
        for status, (_, reasons) in self.bridge_mapping("NZB_REJECTIONS").items():
            for code in reasons:
                self.assertNotIn(
                    code, codes, "bridge reason assigned to multiple statuses"
                )
                codes[code] = status
        return codes
