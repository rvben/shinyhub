"""Regression tests for the documentation card renderer. Requires Pillow."""

import unittest
from importlib.util import module_from_spec, spec_from_file_location
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch


class SocialCardsTest(unittest.TestCase):
    def test_site_shares_artwork_but_keeps_page_text_separate(self):
        # Start with a cold cache, as in a fresh docs build.
        spec = spec_from_file_location("social_cards", Path(__file__).with_name("social-cards.py"))
        cards = module_from_spec(spec)
        spec.loader.exec_module(cards)

        with TemporaryDirectory() as directory:
            site = Path(directory)
            for name, title in (("a", "Overview"), ("b", "A longer guide to running apps"), ("c", "Overview")):
                (site / f"{name}.html").write_text(
                    f'<meta property="og:image" content="https://shinyhub.dev/social/{name}/card.png">'
                    f'<meta property="og:title" content="{title} - ShinyHub">',
                    encoding="utf-8",
                )

            with patch.object(cards, "artwork", wraps=cards.artwork) as artwork:
                cards.draw_site(site)

            first, other, repeat = [(site / "social" / name / "card.png").read_bytes() for name in "abc"]
            self.assertNotEqual(first, other)
            self.assertTrue(first == repeat, "text from another page leaked into the card")
            self.assertCountEqual(
                [call.args[0] for call in artwork.call_args_list],
                ["shinyhub-icon-on-dark.png", "shinyhub-logo-on-dark.png"],
            )


if __name__ == "__main__":
    unittest.main()
