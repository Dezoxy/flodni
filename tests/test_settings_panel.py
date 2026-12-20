"""Static checks for Core's self-contained admin panel."""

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

    def handle_starttag(self, tag, attrs):
        values = dict(attrs)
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

    def handle_data(self, data):
        if self.lasttag == "style":
            self.styles.append(data)


class SettingsPanelTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        panel = Path(__file__).resolve().parents[1] / "internal/daemon/settings.html"
        cls.page = Panel()
        cls.page.feed(panel.read_text(encoding="utf-8"))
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
