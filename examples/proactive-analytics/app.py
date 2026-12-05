"""A report API and read-only MCP endpoint behind ShinyHub's app access gate."""
from contextlib import asynccontextmanager

from fastapi import FastAPI
from mcp.server.fastmcp import FastMCP
from mcp.types import ToolAnnotations

from reports import read_history, report_path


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
