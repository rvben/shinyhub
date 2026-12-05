"""Real Shiny session state exposed through explicit agent capabilities."""

import os
from pathlib import Path

from metrics import LIMITATIONS, METRIC_DEFINITIONS, VIEWS, compare_weeks, report
from shiny import App, reactive, render, ui
from shinyhub_agent import (
    AgentTool,
    AGUIChat,
    BedrockChat,
    OpenAIChat,
    ToolError,
    agent_dependency,
    chat_dependency,
    register,
)

OPENAI_API_KEY = os.environ.get("OPENAI_API_KEY", "").strip()
AGUI_URL = os.environ.get("SHINYHUB_AGENT_AGUI_URL", "").strip()
AGUI_TOKEN = os.environ.get("SHINYHUB_AGENT_AGUI_TOKEN", "").strip()
BEDROCK_MODEL_ID = os.environ.get("SHINYHUB_AGENT_BEDROCK_MODEL_ID", "").strip()
INSTRUCTIONS = (
    "You assist with an illustrative operations dashboard. Use the app tools for "
    "any statement about the current view or metrics. The data is synthetic. "
    "Use the supplied definitions and target checks. Compare weeks with compare_dashboard_weeks. "
    "An error-rate difference is in percentage points. "
    "When asked to change the period, call set_dashboard_period and wait for "
    "approval and the applied result before saying the view changed. "
    "Do not infer incidents, causes, or timelines that are not shown. "
    "Answer briefly and name the reporting period."
)
if AGUI_URL:
    CHAT = AGUIChat(AGUI_URL, AGUI_TOKEN)
elif BEDROCK_MODEL_ID:
    CHAT = BedrockChat(BEDROCK_MODEL_ID, INSTRUCTIONS, os.environ["AWS_REGION"])
elif OPENAI_API_KEY:
    CHAT = OpenAIChat(OPENAI_API_KEY, INSTRUCTIONS)
else:
    CHAT = None

STYLES = """
body { background:#0a101d; color:#edf3ff; }
.agent-demo { max-width:960px; margin:0 auto; padding:48px 24px; }
.agent-demo h1 { font-size:clamp(2rem,5vw,3.2rem); letter-spacing:-.04em; }
.agent-demo p { color:#abbdd3; max-width:660px; line-height:1.6; }
.agent-demo .form-select { max-width:240px; background:#172338; color:#edf3ff; border-color:#45617b; }
.metrics { display:grid; grid-template-columns:repeat(3,1fr); gap:12px; margin-top:30px; }
.metric { padding:24px; background:#142034; border:1px solid #314861; border-radius:14px; }
.metric span { display:block; color:#adc0d4; font-size:.87rem; }
.metric strong { display:block; margin-top:8px; font-size:2rem; letter-spacing:-.03em; font-variant-numeric:tabular-nums; }
.agent-demo h2 { font-size:1.25rem; margin-top:32px; }
.agent-demo details { margin-top:24px; color:#abbdd3; }
.agent-demo details p { margin-top:12px; }
.target-row { display:flex; justify-content:space-between; gap:8px 16px; border-bottom:1px solid #314861; padding:12px 0; flex-wrap:wrap; }
.target-within { color:#86efac; }
.target-above { color:#fde68a; }
.agent-demo :focus-visible { outline:2px solid #7dd3fc; outline-offset:3px; }
@media(max-width:650px) { .metrics { grid-template-columns:1fr; } .target-row { flex-direction:column; } }
"""

app_ui = ui.page_fluid(
    agent_dependency(),
    *([chat_dependency()] if CHAT else []),
    ui.tags.style(STYLES),
    ui.include_js(Path(__file__).parent / "www" / "try-tool.js"),
    ui.div(
        ui.h1("Operations pulse"),
        ui.p(
            "Illustrative request volume, latency and error rates. The dashboard and its assistant use the same reporting definitions and target checks."
        ),
        ui.input_select("period", "Reporting period", list(VIEWS)),
        ui.tags.button(
            "Try a read-only agent tool",
            id="try-agent-tool",
            type="button",
            class_="btn btn-outline-info",
        ),
        ui.tags.p("", id="agent-tool-result", role="status"),
        ui.output_ui("metrics"),
        ui.output_ui("target_checks"),
        ui.tags.details(
            ui.tags.summary("About these metrics"),
            ui.tags.ul(*(ui.tags.li(text) for text in METRIC_DEFINITIONS.values())),
            ui.p(
                "Targets are illustrative maximums, not service commitments. ",
                LIMITATIONS,
            ),
        ),
        class_="agent-demo",
    ),
    title="Operations pulse · ShinyHub",
)


def server(input, output, session):
    selected_period = reactive.value("This week")

    @reactive.effect
    @reactive.event(input.period)
    def _manual_filter_change():
        selected_period.set(input.period())

    async def get_dashboard_state(_args):
        period = selected_period.get()
        return report(period)

    async def compare_dashboard_weeks(_args):
        return compare_weeks()

    async def set_dashboard_period(args):
        period = args["period"]
        previous_period = selected_period.get()
        selected_period.set(period)
        ui.update_select("period", selected=period, session=session)
        return {**(await get_dashboard_state({})), "previous_period": previous_period}

    async def undo_dashboard_period(_args, result):
        if selected_period.get() != result["period"]:
            raise ToolError("stale_view", "The reporting period changed again.")
        previous_period = result["previous_period"]
        selected_period.set(previous_period)
        ui.update_select("period", selected=previous_period, session=session)
        return await get_dashboard_state({})

    register(
        session=session,
        input=input,
        tools=[
            AgentTool(
                "get_dashboard_state",
                "Read selected period, synthetic metrics, definitions and target checks.",
                {"type": "object", "properties": {}, "additionalProperties": False},
                get_dashboard_state,
            ),
            AgentTool(
                "compare_dashboard_weeks",
                "Compare this week and last week with exact differences and target checks.",
                {"type": "object", "properties": {}, "additionalProperties": False},
                compare_dashboard_weeks,
            ),
            AgentTool(
                "set_dashboard_period",
                "Change this viewer's reporting period and return the applied state.",
                {
                    "type": "object",
                    "properties": {"period": {"type": "string", "enum": list(VIEWS)}},
                    "required": ["period"],
                    "additionalProperties": False,
                },
                set_dashboard_period,
                read_only=False,
                confirmation="Change this dashboard's reporting period?",
                describe=lambda args: f"Reporting period = {args['period']}",
                receipt=lambda _args, result: f"View set to {result['period']}",
                undo=undo_dashboard_period,
            ),
        ],
        chat=CHAT,
        allow_browser_writes=False,
        starters=[
            "Which metrics were above target last week?",
            "How did error rate change from last week?",
            "Show last week",
        ],
        notice="Illustrative data only. Verify important figures against the dashboard.",
    )

    @output
    @render.ui
    def metrics():
        values = report(selected_period.get())["metrics"]
        return ui.div(
            ui.div(
                ui.span("Requests"),
                ui.strong(
                    f"{values['requests']:,}"
                    if values.get("requests") is not None
                    else "n/a"
                ),
                class_="metric",
            ),
            ui.div(
                ui.span("P95 latency"),
                ui.strong(
                    f"{values['p95_latency_ms']} ms"
                    if values.get("p95_latency_ms") is not None
                    else "n/a"
                ),
                class_="metric",
            ),
            ui.div(
                ui.span("Error rate"),
                ui.strong(
                    f"{values['error_rate_pct']}%"
                    if values.get("error_rate_pct") is not None
                    else "n/a"
                ),
                class_="metric",
            ),
            class_="metrics",
        )

    @output
    @render.ui
    def target_checks():
        checks = report(selected_period.get())["checks"]
        rows = []
        for key, label, unit in (
            ("p95_latency_ms", "P95 latency", " ms"),
            ("error_rate_pct", "Error rate", "%"),
        ):
            check = checks[key]
            status, css = {
                "within_target": ("Within target", "target-within"),
                "above_target": ("Above target", "target-above"),
                "unavailable": ("Unavailable", ""),
            }[check["status"]]
            rows.append(
                ui.div(
                    ui.span(f"{label}: at most {check['maximum']}{unit}"),
                    ui.strong(status, class_=css),
                    class_="target-row",
                )
            )
        return ui.div(ui.h2("Target checks"), *rows)


app = App(app_ui, server)
