"""Static checks for Core's self-contained admin panel."""

import shutil
import subprocess
import unittest
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import urlsplit


class Panel(HTMLParser):
    def __init__(self):
        super().__init__()
        self.assets = []
        self.external_links = []
        self.styles = []
        self.by_id = {}
        self.forms = {}
        self.submit_buttons = {}
        self.form = None
        self.labels = set()

    def handle_starttag(self, tag, attrs):
        values = dict(attrs)
        if tag == "form":
            self.form = values["id"]
        if tag == "button" and values.get("type") == "submit":
            self.submit_buttons[self.form] = values
        if tag == "label":
            self.labels.add(values.get("for"))
        if "id" in values:
            self.by_id[values["id"]] = values
            self.forms[values["id"]] = self.form
        for key in ("src", "href"):
            url = values.get(key)
            if not url or not urlsplit(url).netloc:
                continue
            if tag == "a":
                self.external_links.append(values)
            else:
                self.assets.append(tag)
        if "style" in values:
            self.styles.append(values["style"])

    def handle_endtag(self, tag):
        if tag == "form":
            self.form = None

    def handle_data(self, data):
        if self.lasttag == "style":
            self.styles.append(data)


class SettingsPanelTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        panel = Path(__file__).resolve().parents[1] / "internal/daemon/settings.html"
        cls.page = Panel()
        cls.source = panel.read_text(encoding="utf-8")
        cls.page.feed(cls.source)
        cls.page.close()

    def test_panel_loads_without_third_party_assets(self):
        self.assertEqual(self.page.assets, [])
        self.assertNotRegex(
            "\n".join(self.page.styles),
            r"""(?i)@import|url\(\s*['"]?(?:https?:)?//""",
        )

    def test_external_links_do_not_send_the_admin_page_as_referrer(self):
        for link in self.page.external_links:
            self.assertIn("noreferrer", link.get("rel", "").split())

    def test_setting_search_is_local_and_labelled(self):
        field = self.page.by_id["setting-search"]
        self.assertIn(field["id"], self.page.labels)
        self.assertIsNone(self.page.forms[field["id"]])
        self.assertNotIn("name", field)
        self.assertEqual(field["type"], "search")
        self.assertEqual(field["autocomplete"], "off")
        self.assertEqual(field["spellcheck"], "false")
        self.assertIn(field["aria-controls"], self.page.by_id)
        self.assertIn(field["aria-describedby"], self.page.by_id)
        self.assertEqual(self.page.by_id["clear-search"]["type"], "button")

    def test_results_and_both_save_outcomes_are_announced(self):
        for name in ("search-status", "flodni-status", "gostorm-status"):
            with self.subTest(name=name):
                self.assertEqual(self.page.by_id[name].get("role"), "status")

    @unittest.skipUnless(shutil.which("node"), "Node is unavailable")
    def test_search_only_matches_static_setting_metadata(self):
        # Exercise the embedded helper in isolation, like panel_slider_test.go.
        start = self.source.index("function matchingSettings(")
        end = self.source.index("\n        }", start) + len("\n        }")
        script = self.source[start:end]
        script += """
const assert = require("node:assert/strict");
const field = {
    name: "plex_token",
    dataset: {nested: "plex.token"},
    get value() { throw Error("inspected a private value"); },
    get placeholder() { throw Error("inspected token status"); }
};
const token = {field, label: "Media Server Token", section: "Media Server"};
const upload = {
    field: {name: "uploadRateLimit", dataset: {}},
    label: "UP Rate", section: "Swarm Limits"
};
const items = [token, upload];
for (const query of ["plex.token", "plex_token", "  TOKEN  Media  "]) {
    assert.deepEqual(matchingSettings(items, query), [token]);
}
assert.deepEqual(matchingSettings(items, "swarm upload"), [upload]);
for (const query of [" ", "private value", ".*", "limits token"]) {
    assert.deepEqual(matchingSettings(items, query), []);
}
"""
        subprocess.run(["node", "-e", script], check=True, timeout=10)

    def test_invalid_number_keeps_a_subgrid_row_for_existing_help(self):
        # Subgrid puts overflow items in its final track. A label, input,
        # validation error and static hint need four separate rows.
        css = " ".join(" ".join(self.page.styles).split())
        self.assertRegex(
            css,
            r"\.form-grid \.form-group:has\([^)]*\.field-error \+ \.hint\)"
            r" *\{[^}]*grid-row: *span 4\b",
        )

    def test_only_settings_submissions_start_disabled(self):
        for name in ("flodni-form", "gostorm-form"):
            self.assertIn("disabled", self.page.submit_buttons[name])
        self.assertNotIn("disabled", self.page.submit_buttons["signin-form"])

    @unittest.skipUnless(shutil.which("node"), "Node is unavailable")
    def test_failed_load_survives_edits_until_its_own_form_loads(self):
        start = self.source.index("function reportStatus(")
        end = self.source.index("async function submitSettings(", start)
        script = """
const assert = require("node:assert/strict");
function fakeForm() {
    const button = {disabled: true}, status = {textContent: "", className: ""};
    status.classList = {contains: name => status.className.split(" ").includes(name)};
    return {
        button, status,
        querySelector(key) { return key === ".status-msg" ? status : button; },
        addEventListener(event, callback) { this[event] = callback; }
    };
}
const left = fakeForm(), right = fakeForm();
const document = {querySelectorAll: () => [left, right]};
"""
        script += self.source[start:end]
        script += """
(async () => {
    const success = async () => {};
    const failure = async () => { throw Error("untrusted detail"); };
    await loadSettings(left, failure);
    await loadSettings(right, success);
    const message = left.status.textContent;
    assert(message && !message.includes("untrusted detail"));
    left.input({isTrusted: true});
    assert.equal(left.status.textContent, message);
    assert(left.button.disabled);
    assert(!right.button.disabled);
    await loadSettings(left, success);
    assert.equal(left.status.textContent, "");
    assert(!left.button.disabled);
    await loadSettings(right, failure);
    assert(right.button.disabled);
    assert(!left.button.disabled);
})().catch(err => { console.error(err); process.exitCode = 1; });
"""
        subprocess.run(["node", "-e", script], check=True, timeout=10)
