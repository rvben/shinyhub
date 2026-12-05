import anyio
import httpx
import pytest
pytest.importorskip("mcp")

from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client
from shiny import App, ui
from shinyhub_agent import Analytics


def test_publication_preserves_shiny_app_and_uses_real_mcp_protocol():
    analytics = Analytics("Published metrics")

    @analytics.tool
    def current_latency() -> dict[str, object]:
        """Return illustrative current latency with its unit."""
        return {"value": 148, "unit": "ms", "synthetic": True}

    def not_registered():
        raise AssertionError("Unregistered functions must not execute")

    app = analytics.attach(App(ui.page_fluid("Dashboard"), lambda input: None))
    assert current_latency()["value"] == 148

    async def exercise():
        async with app.starlette_app.router.lifespan_context(app.starlette_app):
            transport = httpx.ASGITransport(app=app)
            async with httpx.AsyncClient(transport=transport) as http:
                response = await http.get("http://127.0.0.1:8000/")
                assert response.status_code == 200
                assert "Dashboard" in response.text
                async with streamable_http_client(
                    "http://127.0.0.1:8000/mcp", http_client=http
                ) as (read, write, _):
                    async with ClientSession(read, write) as session:
                        await session.initialize()
                        tools = await session.list_tools()
                        assert [t.name for t in tools.tools] == ["current_latency"]
                        assert tools.tools[0].annotations.readOnlyHint
                        result = await session.call_tool("current_latency", {})
                        assert not result.isError
                        assert result.structuredContent == current_latency()
                        result = await session.call_tool("not_registered", {})
                        assert result.isError

    anyio.run(exercise)
    with pytest.raises(RuntimeError, match="before attaching"):
        analytics.tool(not_registered)
