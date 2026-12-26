#!/usr/bin/env python3
"""Draw the link-preview cards of the documentation site.

Every docs page names its own card in its Open Graph tags (see
docs-theme/main.html). After Zensical has built the site, this script reads
each page's title, description, navigation section and address, and draws the
1200 x 630 card that a shared link unfurls with.

  site <site>         Draw the card of every page under <site> that names one.
  card <png> [flags]  Draw one card: --title, --section, --description, --url.
  server <png>        Draw the card the ShinyHub dashboard names, which the
                      application embeds (internal/ui/static/brand/).

The cards are drawn with Pillow from the brand files the application already
ships: the outlined logo PNGs in docs/brand/ and the Manrope and Space Mono
fonts in internal/ui/static/fonts/. Nothing is downloaded and no card is
committed: they are rebuilt with the site, so a renamed page can never keep a
stale card. The dashboard card is the one committed exception, because the
application is built without Pillow; `make server-social-card` redraws it.
"""

from __future__ import annotations

import argparse
import re
import sys
from functools import lru_cache
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import unquote, urlsplit

from PIL import Image, ImageDraw, ImageFilter, ImageFont

ROOT = Path(__file__).resolve().parent.parent
FONTS = ROOT / "internal/ui/static/fonts"
BRAND = ROOT / "docs/brand"
SITE_HOST = "shinyhub.dev"
CARD_PATH = "/social/"
SITE_SUFFIX = " - ShinyHub"
SITE_PREFIX = "ShinyHub - "
PRODUCT_LINE = "Self-hosted R and Python apps"
# The dashboard card: what a link to any ShinyHub server opens.
SERVER_SECTION = "Self-hosted app platform"
SERVER_TITLE = "Your R and Python apps, in one place"
SERVER_DESCRIPTION = "Open, deploy and manage the interactive apps on this server."

WIDTH, HEIGHT = 1200, 630
MARGIN = 80
TEXT_WIDTH = 860

# The dashboard's dark palette (internal/ui/static/style.css) and the logo's
# own blue, so a card reads as the product it links to.
CANVAS = (6, 9, 20)
ACCENT = (56, 189, 248)
LOGO_BLUE = (25, 178, 251)
VIOLET = (99, 102, 241)
TITLE = (240, 244, 255)
BODY = (168, 180, 212)
QUIET = (112, 124, 156)

# The shipped font files are the Latin subset (fonts.css: unicode-range). A
# character outside it would render as an empty box, so it fails the build.
LATIN = re.compile("[\\u0000-\\u00ff\\u0131\\u0152\\u0153\\u02bb\\u02bc\\u02c6\\u02da\\u02dc\\u0304\\u0308\\u0329\\u2000-\\u206f\\u20ac\\u2122\\u2191\\u2193\\u2212\\u2215\\ufeff\\ufffd]*")


@lru_cache(maxsize=None)
def manrope(size: int, weight: int) -> ImageFont.FreeTypeFont:
    font = ImageFont.truetype(str(FONTS / "manrope-latin.woff2"), size)
    font.set_variation_by_axes([weight])
    return font


@lru_cache(maxsize=None)
def space_mono(size: int, bold: bool) -> ImageFont.FreeTypeFont:
    return ImageFont.truetype(str(FONTS / f"space-mono-{700 if bold else 400}-latin.woff2"), size)


def glow(canvas: Image.Image, centre: tuple[int, int], radius: int, colour: tuple[int, int, int], strength: float) -> None:
    layer = Image.new("L", canvas.size, 0)
    x, y = centre
    ImageDraw.Draw(layer).ellipse((x - radius, y - radius, x + radius, y + radius), fill=int(255 * strength))
    layer = layer.filter(ImageFilter.GaussianBlur(radius * 0.55))
    canvas.paste(Image.new("RGB", canvas.size, colour), (0, 0), layer)


def artwork(name: str, width: int, opacity: float = 1.0) -> Image.Image:
    image = Image.open(BRAND / name).convert("RGBA")
    image = image.resize((width, round(image.height * width / image.width)), Image.Resampling.LANCZOS)
    if opacity < 1:
        image.putalpha(image.getchannel("A").point(lambda a: round(a * opacity)))
    return image


@lru_cache(maxsize=1)
def _card_template() -> Image.Image:
    canvas = Image.new("RGB", (WIDTH, HEIGHT), CANVAS)
    glow(canvas, (1080, 600), 460, LOGO_BLUE, 0.34)
    glow(canvas, (40, -40), 360, VIOLET, 0.16)
    # The orbit emblem, large and faint, bleeding off the right edge.
    mark = artwork("shinyhub-icon-on-dark.png", 980, 0.055)
    canvas.paste(mark, (WIDTH - 470, HEIGHT - 600), mark)
    # A hairline across the top in the logo's blue.
    line = Image.new("L", (WIDTH, 4), 0)
    ImageDraw.Draw(line).rectangle((0, 0, WIDTH, 4), fill=255)
    fade = Image.linear_gradient("L").rotate(90, expand=True).resize((WIDTH, 4)).point(lambda v: round(70 + v * 0.7))
    canvas.paste(Image.new("RGB", (WIDTH, 4), LOGO_BLUE), (0, 0), Image.composite(fade, line, line))
    logo = artwork("shinyhub-logo-on-dark.png", 236)
    canvas.paste(logo, (MARGIN, 70), logo)
    return canvas


def width_of(text: str, font: ImageFont.FreeTypeFont, tracking: float = 0) -> float:
    return font.getlength(text) + tracking * max(len(text) - 1, 0)


def balanced(words: list[str], font: ImageFont.FreeTypeFont, limit: float, max_lines: int) -> list[str] | None:
    """The fewest lines that fit, broken so the longest line is as short as possible."""
    for lines in range(1, max_lines + 1):
        best: tuple[float, list[str]] | None = None

        def split(start: int, remaining: int, acc: list[str], widest: float) -> None:
            nonlocal best
            if remaining == 1:
                line = " ".join(words[start:])
                w = max(widest, width_of(line, font))
                if w <= limit and (best is None or w < best[0]):
                    best = (w, acc + [line])
                return
            for end in range(start + 1, len(words) - remaining + 2):
                line = " ".join(words[start:end])
                w = width_of(line, font)
                if w > limit:
                    break
                split(end, remaining - 1, acc + [line], max(widest, w))

        if len(words) >= lines:
            split(0, lines, [], 0)
        if best is not None:
            return best[1]
    return None


def clipped(text: str, font: ImageFont.FreeTypeFont, limit: float, max_lines: int) -> list[str]:
    """Greedy lines for body text, ending in an ellipsis when it runs over."""
    lines: list[str] = []
    words = text.split()
    while words and len(lines) < max_lines:
        line = words.pop(0)
        while words and width_of(f"{line} {words[0]}", font) <= limit:
            line = f"{line} {words.pop(0)}"
        lines.append(line)
    if words:
        last = lines[-1]
        while last and width_of(f"{last}…", font) > limit:
            last = last.rsplit(" ", 1)[0] if " " in last else last[:-1]
        lines[-1] = last.rstrip(",;:.") + "…"
    return lines


def tracked(draw: ImageDraw.ImageDraw, xy: tuple[float, float], text: str, font: ImageFont.FreeTypeFont, fill, tracking: float) -> None:
    x, y = xy
    for char in text:
        draw.text((x, y), char, font=font, fill=fill)
        x += font.getlength(char) + tracking


# The text block sits between the logo and the address, centred in this band.
BAND_TOP, BAND_BOTTOM = 172, HEIGHT - 118
EYEBROW_STEP, BODY_GAP, BODY_STEP = 44, 26, 40


def block_height(title_size: int, title_lines: int, body_lines: int) -> int:
    height = EYEBROW_STEP + round(title_size * 1.1) * title_lines
    return height + (BODY_GAP + BODY_STEP * body_lines if body_lines else 0)


def layout(title: str, description: str) -> tuple[ImageFont.FreeTypeFont, list[str], ImageFont.FreeTypeFont, list[str]]:
    """The largest title that fits three lines, with as much description as still fits."""
    body = manrope(28, 500)
    for size in range(80, 46, -2):
        font = manrope(size, 800)
        lines = balanced(title.split(), font, TEXT_WIDTH, 3)
        # Three lines at full size crowd the address; they start smaller.
        if lines is None or (len(lines) == 3 and size > 68):
            continue
        for body_lines in (3, 2, 1, 0):
            text = clipped(description, body, TEXT_WIDTH, body_lines) if body_lines else []
            # A long title keeps the description short, so the title leads.
            if len(lines) + len(text) > 4:
                continue
            if block_height(size, len(lines), len(text)) <= BAND_BOTTOM - BAND_TOP:
                return font, lines, body, text
    raise SystemExit(f"social cards: the title {title!r} does not fit on a card")


def draw_card(path: Path, title: str, section: str, description: str, url: str) -> None:
    for label, text in (("title", title), ("section", section), ("description", description), ("address", url)):
        if not LATIN.fullmatch(text):
            raise SystemExit(f"social cards: the {label} {text!r} has characters the card fonts lack")
    # Pillow draws in place. Keep the shared artwork free of page-specific text.
    canvas = _card_template().copy()
    draw = ImageDraw.Draw(canvas)

    title_font, title_lines, body_font, body_lines = layout(title, description)
    height = block_height(title_font.size, len(title_lines), len(body_lines))
    y = BAND_TOP + (BAND_BOTTOM - BAND_TOP - height) // 2
    eyebrow = manrope(22, 700)
    tracked(draw, (MARGIN, y), section.upper(), eyebrow, ACCENT, 2.6)
    y += EYEBROW_STEP
    step = round(title_font.size * 1.1)
    for line in title_lines:
        draw.text((MARGIN - 3, y), line, font=title_font, fill=TITLE)
        y += step
    if body_lines:
        y += BODY_GAP
        for line in body_lines:
            draw.text((MARGIN, y), line, font=body_font, fill=BODY)
            y += BODY_STEP

    # A card without an address (the dashboard's, whose server can live at any
    # host) leaves the footer empty rather than naming the wrong one.
    if url:
        parts = urlsplit(url)
        host, rest = parts.netloc, parts.path.rstrip("/")
        mono = space_mono(22, False)
        footer_y = HEIGHT - 78
        draw.text((MARGIN, footer_y), host, font=space_mono(22, True), fill=TITLE)
        if rest:
            draw.text((MARGIN + space_mono(22, True).getlength(host), footer_y), rest, font=mono, fill=QUIET)
    path.parent.mkdir(parents=True, exist_ok=True)
    canvas.save(path, optimize=True)


class Page(HTMLParser):
    def __init__(self) -> None:
        super().__init__()
        self.meta: dict[str, str] = {}
        self.crumbs: list[str] = []
        self._depth = 0
        self._crumb: list[str] | None = None

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "meta" and (attrs.get("property") or attrs.get("name")):
            self.meta[attrs.get("property") or attrs.get("name")] = attrs.get("content") or ""
        if tag == "nav" and "md-path" in (attrs.get("class") or "").split():
            self._depth = 1
        elif self._depth:
            if tag == "nav":
                self._depth += 1
            if tag == "a":
                self._crumb = []

    def handle_endtag(self, tag):
        if self._depth and tag == "a" and self._crumb is not None:
            self.crumbs.append(" ".join("".join(self._crumb).split()))
            self._crumb = None
        if self._depth and tag == "nav":
            self._depth -= 1

    def handle_data(self, data):
        if self._crumb is not None:
            self._crumb.append(data)


def draw_site(site: Path) -> int:
    drawn = 0
    for html in sorted(site.rglob("*.html")):
        page = Page()
        page.feed(html.read_text(encoding="utf-8"))
        image = urlsplit(page.meta.get("og:image", ""))
        if image.netloc != SITE_HOST or not image.path.startswith(CARD_PATH):
            continue
        title = page.meta["og:title"].removesuffix(SITE_SUFFIX).removeprefix(SITE_PREFIX)
        # The breadcrumb ends with the page's own navigation section; a page
        # outside every section (the home page) carries the product line.
        sections = [crumb for crumb in page.crumbs if crumb and crumb != "Home"]
        section = sections[-1] if sections else PRODUCT_LINE
        url = page.meta.get("og:url") or f"https://{SITE_HOST}/"
        draw_card(site / unquote(image.path).lstrip("/"), title, section, page.meta.get("og:description", ""), url)
        drawn += 1
    if drawn == 0:
        raise SystemExit(f"social cards: no page under {site} names a card in {CARD_PATH}")
    print(f"social cards: drew {drawn} cards")
    return 0


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    site = commands.add_parser("site")
    site.add_argument("site", type=Path)
    card = commands.add_parser("card")
    card.add_argument("png", type=Path)
    card.add_argument("--title", required=True)
    card.add_argument("--section", default="ShinyHub")
    card.add_argument("--description", default="")
    card.add_argument("--url", default=f"https://{SITE_HOST}/")
    server = commands.add_parser("server")
    server.add_argument("png", type=Path)
    args = parser.parse_args(argv)
    if args.command == "site":
        return draw_site(args.site)
    if args.command == "server":
        draw_card(args.png, SERVER_TITLE, SERVER_SECTION, SERVER_DESCRIPTION, "")
        return 0
    draw_card(args.png, args.title, args.section, args.description, args.url)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
