#!/usr/bin/env python3
"""Check the small static site without network or third-party dependencies."""
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import urlsplit, unquote
from xml.etree import ElementTree as ET

ROOT = Path(__file__).resolve().parent / "public"
DOMAIN = "https://perfuncted.com"
PAGES = {"/", "/wayland/", "/agents/", "/docs/"}

class Page(HTMLParser):
    def __init__(self, path):
        super().__init__()
        self.path = path
        self.h1 = 0
        self.ids = set()
        self.links = []
        self.canonical = None
        self.description = None
        self.title = 0
        self.feed(path.read_text(encoding="utf-8"))
    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        if tag == "h1":
            self.h1 += 1
        if tag == "title":
            self.title += 1
        if a.get("id"):
            self.ids.add(a["id"])
        if tag == "link" and a.get("rel") == "canonical":
            self.canonical = a.get("href")
        if tag == "meta" and a.get("name") == "description":
            self.description = a.get("content")
        if tag in {"a", "link"} and a.get("href"):
            self.links.append(a["href"])

def file_for(url_path):
    return ROOT / (url_path.lstrip("/") + "index.html" if url_path.endswith("/") else url_path.lstrip("/"))

parsed = {path: Page(file_for(path)) for path in PAGES}
assert all(p.h1 == 1 and p.title == 1 and p.description for p in parsed.values()), "Each page needs one title, H1 and description"
for path, page in parsed.items():
    assert page.canonical == DOMAIN + path, f"Bad canonical on {path}"
    for link in page.links:
        target = urlsplit(link)
        if target.scheme or target.netloc:
            continue
        dest = unquote(target.path) or path
        assert dest.startswith("/"), f"Use root-relative internal paths: {link}"
        assert file_for(dest).is_file(), f"Broken link {path}: {link}"
        if target.fragment:
            assert dest in parsed and unquote(target.fragment) in parsed[dest].ids, f"Broken fragment: {link}"
sitemap = ET.parse(ROOT / "sitemap.xml")
assert {e.text for e in sitemap.findall(".//{*}loc")} == {DOMAIN + p for p in PAGES}
assert DOMAIN + "/sitemap.xml" in (ROOT / "robots.txt").read_text()
assert (ROOT / "404.html").is_file()
print(f"Validated {len(PAGES)} pages, internal links, canonical URLs, sitemap, robots.txt and 404 page.")
