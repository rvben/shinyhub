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

    assert analytics.manifest_settings() == {
        "mcp": True, "mcp_tools": ["current_latency"],
        "mcp_tool_descriptions": {"current_latency": "Return illustrative current latency with its unit."}
    }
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


def test_result_provenance_keeps_missing_capture_and_value(monkeypatch):
    from datetime import datetime, timedelta, timezone
    from shinyhub_agent import analytical_result

    monkeypatch.setenv("SHINYHUB_APP_SLUG", "metrics")
    result = analytical_result(None, unit="ms", definition="95th percentile latency",
                               source="daily report", source_captured_at=None)
    assert result["value"] is None
    assert result["source_captured_at"] is None
    assert result["dashboard_path"] == "/app/metrics/"
    assert datetime.fromisoformat(result["generated_at"]).utcoffset() == timedelta(0)
    captured = datetime(2026, 1, 1, 12, tzinfo=timezone(timedelta(hours=1)))
    known = analytical_result(0, unit="ms", definition="Latency",
                              source="daily report", source_captured_at=captured)
    assert known["value"] == 0
    assert known["source_captured_at"] == "2026-01-01T11:00:00+00:00"
    with pytest.raises(ValueError, match="timezone"):
        analytical_result(1, unit="ms", definition="Latency", source="daily report",
                          source_captured_at=datetime(2026, 1, 1))


def test_delegated_tool_call_on_remote_worker_preserves_browser_host_checks():
    analytics = Analytics()

    @analytics.tool
    def current_latency() -> dict[str, int]:
        """Get the current latency."""
        return {"latency": 148}

    app = analytics.attach(App(ui.page_fluid("Dashboard"), lambda input: None))

    async def exercise():
        async with app.starlette_app.router.lifespan_context(app.starlette_app):
            transport = httpx.ASGITransport(app=app)
            async with httpx.AsyncClient(transport=transport) as http:
                body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                        "params": {"name": "current_latency", "arguments": {}}}
                for extra, status in [
                    ({}, 421),
                    ({"X-Shinyhub-Analytics-Call": "1", "Origin": "https://outside.invalid"}, 421),
                    ({"X-Shinyhub-Analytics-Call": "1"}, 200),
                ]:
                    reply = await http.post("http://worker.invalid:8000/mcp", json=body,
                        headers={"Accept": "application/json, text/event-stream", **extra})
                    assert reply.status_code == status
                    if status == 200:
                        assert reply.json()["result"]["structuredContent"] == {"latency": 148}

    anyio.run(exercise)


def test_client_prefetches_once_and_distinguishes_errors_from_report_data():
    from unittest.mock import AsyncMock

    from mcp.types import CallToolResult
    from shinyhub_agent import read_report_snapshot

    async def exercise():
        session = AsyncMock(spec=ClientSession)
        signal = {"status": "unavailable", "retryable": False}
        for payload in ({"reports": []}, signal):
            session.call_tool.return_value = CallToolResult(content=[], structuredContent=payload)
            assert await read_report_snapshot(session, "metrics") == payload
        session.call_tool.return_value = CallToolResult(content=[], isError=True, structuredContent=signal)
        assert await read_report_snapshot(session, "metrics") is None
        session.call_tool.return_value = CallToolResult(content=[], isError=True)
        with pytest.raises(RuntimeError, match="could not retrieve"):
            await read_report_snapshot(session, "metrics")
        session.call_tool.return_value = CallToolResult(content=[])
        with pytest.raises(ValueError, match="without a structured object"):
            await read_report_snapshot(session, "metrics")
        assert session.call_tool.await_count == 5
        for invocation in session.call_tool.await_args_list:
            assert invocation.args == ("get_report_snapshot", {"slug": "metrics"})

    anyio.run(exercise)
