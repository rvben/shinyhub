from pathlib import Path

from shiny import App, reactive, ui
from shinyhub_bookmarks import Field, bookmarking_dependency, register


def app_ui(request):
    nav = Path(__file__).resolve().parents[3] / "internal/appnav/assets/nav.min.js"
    return ui.page_fluid(
        bookmarking_dependency(),
        ui.input_select(
            "period", "Period", {"this_week": "This week", "custom": "Custom"}
        ),
        ui.input_date_range(
            "daterange", "Date range", start="2026-11-30", end="2026-12-01"
        ),
        ui.input_action_button("change_dates", "Change dates"),
        ui.tags.script(
            ui.HTML(nav.read_text(encoding="utf-8")),
            id="shinyhub-app-nav",
            **{"data-nav-url": "/nav.json", "data-current-name": "Date filters"},
        ),
    )


def server(input, output, session):
    register(
        session=session,
        input=input,
        fields={
            "period": Field("Period", baseline="this_week"),
            "daterange": Field(
                "Date range",
                depends_on=("period",),
                include_when=lambda values: values["period"] == "custom",
            ),
        },
    )

    @reactive.effect
    @reactive.event(input.change_dates)
    def change_dates():
        ui.update_date_range("daterange", start="2026-12-04", end="2026-12-05")


app = App(app_ui, server, bookmark_store="url")
