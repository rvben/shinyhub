#!/usr/bin/env python3
"""Publish the ShinyHub logo files on the documentation site.

The outlined SVGs in internal/ui/static/brand/ are the only source. This script
gives them public download names and derives the high-resolution PNGs that
slide tools and content management systems need, because those often reject
SVG uploads, plus the logo-only card that pages without a card of their own
(the error page) show in link previews.

  render        Rasterize the PNGs into docs/brand/ and record the hash of every
                input in scripts/brand-assets.sha256. Needs rsvg-convert.
  check         Fail when an input changed since the PNGs were rendered.
  stage <docs>  Copy the SVGs into <docs>/brand/ under their public names.

The SVGs are copied at build time rather than committed under docs/, so the
download is always byte-identical to the file the application serves. The PNGs
are committed because CI has no rasterizer; the hash manifest is what stops
them from silently going stale.
"""

from __future__ import annotations

import hashlib
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SOURCE_DIR = ROOT / "internal/ui/static/brand"
PNG_DIR = ROOT / "docs/brand"
MANIFEST = ROOT / "scripts/brand-assets.sha256"

# Public name -> source SVG. "on-light" files have dark artwork for light
# backgrounds; "on-dark" files have light artwork for dark backgrounds.
SVGS = {
    "shinyhub-logo-on-light.svg": "orbit-hub-lockup-light.svg",
    "shinyhub-logo-on-dark.svg": "orbit-hub-lockup-dark.svg",
    "shinyhub-icon-on-light.svg": "orbit-hub-mark-light.svg",
    "shinyhub-icon-on-dark.svg": "orbit-hub-mark-dark.svg",
}

# Widths large enough for a full-screen slide or print at a few inches.
PNG_WIDTHS = {
    "shinyhub-logo-on-light.png": ("shinyhub-logo-on-light.svg", 2400),
    "shinyhub-logo-on-dark.png": ("shinyhub-logo-on-dark.svg", 2400),
    "shinyhub-icon-on-light.png": ("shinyhub-icon-on-light.svg", 1024),
    "shinyhub-icon-on-dark.png": ("shinyhub-icon-on-dark.svg", 1024),
}

# Opaque images built from one on-dark SVG centred on the dashboard canvas
# colour: name -> (artwork, canvas width, canvas height, artwork share of the
# width). The avatar matches apple-touch-icon.png. The social card is the
# logo-only 1200 x 630 link preview of a docs page without its own card.
TILE = "#060914"
COMPOSITES = {
    "shinyhub-avatar.png": ("shinyhub-icon-on-dark.svg", 1024, 1024, 0.6),
    "shinyhub-social-card.png": ("shinyhub-logo-on-dark.svg", 1200, 630, 0.62),
}


def inputs() -> list[Path]:
    return [Path(__file__).resolve()] + [SOURCE_DIR / name for name in sorted(set(SVGS.values()))]


def manifest_text() -> str:
    lines = []
    for path in inputs():
        digest = hashlib.sha256(path.read_bytes()).hexdigest()
        lines.append(f"{digest}  {path.relative_to(ROOT).as_posix()}")
    return "\n".join(lines) + "\n"


def composite_svg(artwork: str, canvas_width: int, canvas_height: int, share: float) -> str:
    svg = (SOURCE_DIR / SVGS[artwork]).read_text(encoding="utf-8")
    svg = re.sub(r"^<\?xml[^>]*>\s*", "", svg)
    box = re.search(r'viewBox="([\d.\s-]+)"', svg)
    if box is None:
        raise SystemExit(f"brand assets: {artwork} has no viewBox")
    _, _, vb_width, vb_height = (float(v) for v in box.group(1).split())
    width = canvas_width * share
    height = width * vb_height / vb_width
    x = (canvas_width - width) / 2
    y = (canvas_height - height) / 2
    # Position the nested root <svg>; it keeps its own viewBox and ids.
    svg = re.sub(
        r'<svg ([^>]*?)width="[^"]*" height="[^"]*"',
        lambda m: f'<svg {m.group(1)}x="{x:.3f}" y="{y:.3f}" width="{width:.3f}" height="{height:.3f}"',
        svg,
        count=1,
    )
    return (
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{canvas_width}" height="{canvas_height}" '
        f'viewBox="0 0 {canvas_width} {canvas_height}">'
        f'<rect width="{canvas_width}" height="{canvas_height}" fill="{TILE}"/>{svg}</svg>\n'
    )


def rasterize(svg: Path, png: Path, width: int) -> None:
    subprocess.run(["rsvg-convert", "--width", str(width), "--keep-aspect-ratio", "--output", str(png), str(svg)], check=True)


def render() -> int:
    if shutil.which("rsvg-convert") is None:
        print("brand assets: rsvg-convert is required (brew install librsvg)", file=sys.stderr)
        return 1
    PNG_DIR.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as scratch:
        staged = Path(scratch)
        stage(staged)
        for png, (svg, width) in PNG_WIDTHS.items():
            rasterize(staged / "brand" / svg, PNG_DIR / png, width)
        for png, (artwork, canvas_width, canvas_height, share) in COMPOSITES.items():
            composed = staged / f"{png}.svg"
            composed.write_text(composite_svg(artwork, canvas_width, canvas_height, share), encoding="utf-8")
            rasterize(composed, PNG_DIR / png, canvas_width)
    MANIFEST.write_text(manifest_text(), encoding="utf-8")
    print(f"brand assets: rendered {len(PNG_WIDTHS) + len(COMPOSITES)} PNGs into {PNG_DIR.relative_to(ROOT)}")
    return 0


def check() -> int:
    problems = []
    expected = sorted([*PNG_WIDTHS, *COMPOSITES])
    present = sorted(p.name for p in PNG_DIR.glob("*.png")) if PNG_DIR.is_dir() else []
    if present != expected:
        problems.append(f"docs/brand/ holds {present}, expected {expected}")
    if not MANIFEST.is_file() or MANIFEST.read_text(encoding="utf-8") != manifest_text():
        problems.append("a logo source or this script changed since the PNGs were rendered")
    for problem in problems:
        print(f"brand assets: {problem}", file=sys.stderr)
    if problems:
        print("brand assets: run `make brand-assets` and commit the result", file=sys.stderr)
        return 1
    return 0


def stage(docs: Path) -> None:
    target = docs / "brand"
    target.mkdir(parents=True, exist_ok=True)
    for public, source in SVGS.items():
        shutil.copyfile(SOURCE_DIR / source, target / public)


def main(argv: list[str]) -> int:
    if argv[:1] == ["render"] and len(argv) == 1:
        return render()
    if argv[:1] == ["check"] and len(argv) == 1:
        return check()
    if argv[:1] == ["stage"] and len(argv) == 2:
        stage(Path(argv[1]))
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
