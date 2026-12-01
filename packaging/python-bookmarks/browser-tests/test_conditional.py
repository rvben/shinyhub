import json
from pathlib import Path
from urllib.parse import parse_qs, urlencode, urlsplit

import pytest
from playwright.sync_api import expect
from shiny.run import run_shiny_app


@pytest.mark.parametrize("width,legacy_period", [(390, "retired"), (1280, "this_week")])
def test_conditional_bookmarks_round_trip_through_the_copy_dialog(
    page, width, legacy_period
):
    page.set_viewport_size({"width": width, "height": 720})
    page.add_init_script(
        """
        const attach = Element.prototype.attachShadow;
        Element.prototype.attachShadow = function (options) {
            const root = attach.call(this, options);
            if (this.id === 'shinyhub-app-nav-host') window.bookmarkNav = root;
            return root;
        };
        window.addEventListener('shinyhub:bookmark:result', event => {
            window.bookmarkReply = event.detail;
        });
        window.addEventListener('shinyhub:bookmark:error', event => {
            window.bookmarkReply = event.detail;
        });
        """
    )
    page.route("**/nav.json", lambda route: route.fulfill(json={"apps": []}))

    def click(selector):
        page.evaluate(
            "selector => window.bookmarkNav.querySelector(selector).click()", selector
        )

    def copy_link():
        page.evaluate("window.bookmarkReply = null")
        click(".bookmark-primary")
        reply = page.wait_for_function("window.bookmarkReply").json_value()
        assert "url" in reply, reply
        return reply["url"]

    with run_shiny_app(
        Path(__file__).with_name("conditional_app.py"), wait_for_start=True
    ) as app:
        legacy = urlencode(
            {
                "period": json.dumps(legacy_period),
                "daterange": json.dumps(["2026-11-01", "2026-11-15"]),
            }
        )
        page.goto(app.url + "?_inputs_&" + legacy)
        page.wait_for_function(
            """window.bookmarkNav?.querySelector('.root').classList.contains('bookmark-ready')
            && !new URLSearchParams(location.search).has('daterange')"""
        )
        click(".bookmark-trigger")
        page.wait_for_function(
            """() => [...window.bookmarkNav.querySelectorAll('.bookmark-field-label')]
            .map(node => node.textContent).join() === 'Period'"""
        )
        preset = copy_link()
        assert parse_qs(urlsplit(preset).query) == {"period": ['"this_week"']}
        page.keyboard.press("Escape")

        page.select_option("#period", "custom")
        page.click("#change_dates")
        dates = page.locator("#daterange input")
        expect(dates.nth(1)).to_have_value("2026-12-05")
        page.wait_for_function(
            """() => JSON.parse(new URLSearchParams(location.search).get('daterange'))?.[1]
            === '2026-12-05'"""
        )
        click(".bookmark-trigger")
        click(".bookmark-change")
        page.wait_for_function(
            """getComputedStyle(window.bookmarkNav.querySelector('.bookmark-panel')).opacity === '1'"""
        )
        bounds = page.evaluate(
            """window.bookmarkNav.querySelector('.bookmark-panel').getBoundingClientRect().toJSON()"""
        )
        assert 0 <= bounds["left"] < bounds["right"] <= width
        dependency = page.evaluate(
            """window.bookmarkNav.querySelector('.bookmark-field-dependency').textContent"""
        )
        assert dependency == "Requires Period"

        def checked():
            return page.evaluate(
                """[...window.bookmarkNav.querySelectorAll('.bookmark-check')]
                .map(check => check.checked)"""
            )

        click('[data-bookmark-id="period"]')
        assert checked() == [False, False]
        click('[data-bookmark-id="daterange"]')
        assert checked() == [True, True]
        copied = copy_link()
        assert copied == page.url
        # The readable form survives history.replaceState and restores below.
        assert "%22," in copied and "%2C" not in copied

        page.goto(copied)
        expect(page.locator("#period")).to_have_value("custom")
        expect(dates.nth(0)).to_have_value("2026-12-04")
        expect(dates.nth(1)).to_have_value("2026-12-05")

        page.wait_for_function(
            "window.bookmarkNav?.querySelector('.root').classList.contains('bookmark-ready')"
        )
        click(".bookmark-trigger")
        click(".bookmark-change")
        page.evaluate(
            "window.bookmarkNav.querySelector('[data-bookmark-id=daterange]').focus()"
        )
        page.eval_on_selector(
            "#period",
            """field => {
                field.value = 'this_week';
                field.dispatchEvent(new Event('change', {bubbles: true}));
            }""",
        )
        page.wait_for_function(
            """() => !window.bookmarkNav.querySelector('[data-bookmark-id=daterange]')
            && window.bookmarkNav.activeElement === window.bookmarkNav.querySelector('.bookmark-change')"""
        )
        page.wait_for_function("!new URLSearchParams(location.search).has('daterange')")
