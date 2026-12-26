#!/usr/bin/env bash
# docs-verify-payload.sh
#
# Checks the built site/ directory for the files the public documentation must
# carry and for internal material or stray standalone HTML it must not.
set -e
test -f site/index.html
test -f site/getting-started/installation/index.html
test -f site/demo/index.html
test -f site/images/favicon.png
test -f site/search.json
test -f site/_redirects
test -f site/stylesheets/extra.css
test -f site/logo/index.html
for asset in logo-on-light logo-on-dark icon-on-light icon-on-dark; do
  test -f "site/brand/shinyhub-$asset.svg"
  test -f "site/brand/shinyhub-$asset.png"
done
test -f site/brand/shinyhub-avatar.png
test -f site/brand/shinyhub-social-card.png
test ! -e site/superpowers
test ! -e site/reports
unexpected_html="$(find site -mindepth 1 -maxdepth 1 -type f -name '*.html' ! -name index.html ! -name 404.html -print)"
if [[ -n "$unexpected_html" ]]; then
  echo "Unexpected standalone HTML in the public documentation payload:" >&2
  echo "$unexpected_html" >&2
  exit 1
fi

# Check served links, not Markdown source paths: Zensical rewrites links to
# repository files outside docs/ into nonexistent paths on the published site.
python3 - <<'PYTHON'
import struct
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import unquote, urljoin, urlsplit


class Links(HTMLParser):
    def __init__(self):
        super().__init__()
        self.hrefs = []
        self.anchors = set()
        self.downloads = []
        self.meta = {}
        self.canonical = None
        self.title = ""
        self.in_title = False

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if attrs.get("id"):
            self.anchors.add(attrs["id"])
        if tag == "a" and attrs.get("name"):
            self.anchors.add(attrs["name"])
        if tag == "meta":
            key = attrs.get("property") or attrs.get("name")
            if key:
                self.meta[key] = attrs.get("content")
        elif tag == "link" and attrs.get("rel") == "canonical":
            self.canonical = attrs.get("href")
        elif tag == "title":
            self.in_title = True
        elif tag == "a":
            if attrs.get("href"):
                self.hrefs.append(attrs["href"])
                if "download" in attrs:
                    self.downloads.append((attrs["href"], attrs["download"]))

    def handle_endtag(self, tag):
        if tag == "title":
            self.in_title = False

    def handle_data(self, data):
        if self.in_title:
            self.title += data


root = Path("site").resolve()
anchors = {}
fragments = set()
missing = set()
misnamed = set()
unshareable = set()
for page in root.rglob("*.html"):
    if page.name == "404.html":
        # The error document is served at arbitrary request paths.
        continue
    url = "/" + page.relative_to(root).as_posix()
    if url.endswith("/index.html"):
        url = url.removesuffix("index.html")
    links = Links()
    links.feed(page.read_text(encoding="utf-8"))
    anchors[page] = links.anchors
    for href in links.hrefs:
        target_url = urlsplit(urljoin("https://shinyhub.dev" + url, href))
        if target_url.netloc != "shinyhub.dev" or target_url.scheme not in ("http", "https"):
            continue
        target = (root / unquote(target_url.path).lstrip("/")).resolve()
        if not target.is_relative_to(root):
            missing.add((str(page.relative_to(root)), target_url.path))
            continue
        if not target.is_file():
            index = target / "index.html"
            target = index if index.is_file() else Path(str(target) + ".html")
        if not target.is_file():
            missing.add((str(page.relative_to(root)), target_url.path))
        elif target_url.fragment and target.suffix == ".html":
            fragments.add((page, target, unquote(target_url.fragment)))
    # A bare `{ download }` in Markdown renders download="download", which
    # saves every file as "download"; the name must be the file's own.
    for href, name in links.downloads:
        expected = unquote(urlsplit(href).path).rsplit("/", 1)[-1]
        if name != expected:
            misnamed.add((str(page.relative_to(root)), href, name))
    # A shared link unfurls from these tags; without them a preview shows no
    # image, or whatever picture the page happens to contain.
    share = links.meta
    problems = [key for key in ("og:title", "og:url", "og:image", "twitter:card") if not share.get(key)]
    if share.get("og:description") != share.get("description"):
        problems.append("og:description differs from the page description")
    if share.get("og:url") and share.get("og:url") != links.canonical:
        problems.append("og:url differs from the canonical URL")
    if share.get("og:title") != links.title.strip():
        problems.append("og:title differs from the document title")
    image = urlsplit(share.get("og:image") or "")
    image_file = root / unquote(image.path).lstrip("/")
    if image.scheme != "https" or image.netloc != "shinyhub.dev" or not image_file.is_file():
        problems.append(f"og:image {share.get('og:image')!r} is not a published file")
    else:
        # The declared size lets a preview lay out before the image arrives;
        # a card of another size is cropped or letterboxed.
        header = image_file.read_bytes()[:24]
        size = struct.unpack(">II", header[16:24]) if header[:8] == b"\x89PNG\r\n\x1a\n" else None
        declared = (share.get("og:image:width"), share.get("og:image:height"))
        if size != (1200, 630) or declared != ("1200", "630"):
            problems.append(f"og:image is {size or 'not a PNG'}, declared {declared}, not 1200 x 630")
    for problem in problems:
        unshareable.add((str(page.relative_to(root)), problem))
# A link can point to a page visited later in the walk.
for page, target, fragment in fragments:
    if fragment not in anchors.get(target, set()):
        missing.add((str(page.relative_to(root)), f"/{target.relative_to(root)}#{fragment}"))
for page, href, name in sorted(misnamed):
    print(f"{page}: download link {href} saves as {name!r}")
if missing:
    for page, target in sorted(missing):
        print(f"{page}: missing published link target {target}")
for page, problem in sorted(unshareable):
    print(f"{page}: link preview: {problem}")
if missing or misnamed or unshareable:
    raise SystemExit(1)
PYTHON
