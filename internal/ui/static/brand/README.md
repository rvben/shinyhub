# Orbit Hub application assets

These are the production-ready Orbit Hub assets embedded in and served by the
application.

- CSS serves the outlined SVG lockups and marks from this directory.
- PNG lockups are trimmed and resized to 768 px wide; PNG marks are 256 px wide
  and remain available as compatibility fallbacks.
- Theme-specific 16 px and 32 px favicons retain transparency and are rendered
  from the matching light/dark SVG marks.
- `favicon.ico` is the universal fallback on a Deep Space tile.
- `apple-touch-icon.png` is an opaque 180 px Deep Space application icon.
- `social-card.png` is the 1200 x 630 link-preview card the dashboard shell
  names in its Open Graph tags. `make server-social-card` redraws it with
  `scripts/social-cards.py`, which also draws the per-page cards of the
  documentation site at build time.
- The matching documentation favicon lives in `docs/images/`.
- The documentation site publishes the four SVGs as public downloads, copied at
  build time by `scripts/brand-assets.py`, along with high-resolution PNGs and
  a square avatar and a logo-only 1200 x 630 card (the preview of the error
  page) rendered from them into `docs/brand/`. After changing an SVG, run
  `make brand-assets`; the docs build refuses PNGs rendered from an older
  source.

The CSS in `../style.css` selects the correct lockup and mark from the resolved
`data-theme`. The media-qualified favicon links in `../index.html` follow the
browser chrome theme. An operator favicon override replaces the entire stock
icon set; other branding combinations retain it as the fallback.
