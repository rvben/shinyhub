"""A report API and read-only MCP endpoint behind ShinyHub's app access gate."""
from contextlib import asynccontextmanager
from datetime import date
from typing import Annotated, Literal

from fastapi import FastAPI
from pydantic import Field
from mcp.server.fastmcp import FastMCP
from mcp.types import ToolAnnotations

from reports import compare_dates, read_history, report_path


def create_app():
    mcp = FastMCP("Operations reports", stateless_http=True, json_response=True,
                  max_request_body_size=16384)
    read_only = ToolAnnotations(readOnlyHint=True, destructiveHint=False,
                                idempotentHint=True, openWorldHint=False)

    @mcp.tool(annotations=read_only, structured_output=True)
    def latest_report() -> dict[str, object]:
        """Read the latest published synthetic operations report, or unavailable."""
        history = read_history(report_path())
        return {"status": "available" if history else "unavailable",
                "report": history[-1] if history else None}

    @mcp.tool(annotations=read_only, structured_output=True)
    def report_history() -> dict[str, object]:
        """Read up to 30 published daily reports, oldest first, with notification history."""
        return {"reports": read_history(report_path())}

    @mcp.tool(annotations=read_only, structured_output=True)
    def compare_report_dates(
        metric: Annotated[Literal["p95_latency_ms", "error_rate_pct"],
                          Field(description="Metric to compare: 95th percentile latency in ms, or error rate in percent")],
        start_date: Annotated[date, Field(description="UTC report date to compare from, as YYYY-MM-DD")],
        end_date: Annotated[date, Field(description="UTC report date to compare to, as YYYY-MM-DD")],
    ) -> dict[str, object]:
        """Compare a metric on two UTC report dates, returning both values and the end minus start difference."""
        return compare_dates(read_history(report_path()), metric, start_date, end_date)

    @asynccontextmanager
    async def lifespan(_app):
        async with mcp.session_manager.run():
            yield

    app = FastAPI(title="Operations reports", lifespan=lifespan)
    app.get("/")(latest_report)
    app.get("/reports")(report_history)
    app.mount("/", mcp.streamable_http_app())
    return app


app = create_app()
