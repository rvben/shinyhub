from datetime import datetime, timedelta, timezone

from fastapi.testclient import TestClient

from app import create_app
from reports import publish, report_path, read_history

START = datetime(2026, 1, 1, tzinfo=timezone.utc)
BAD = {"p95_latency_ms": 164, "error_rate_pct": 0.5}
GOOD = {"p95_latency_ms": 150, "error_rate_pct": 0.4}


def test_daily_publication_and_notifications(tmp_path, monkeypatch):
    monkeypatch.setenv("SHINYHUB_APP_SLUG", "operations-test")
    path = tmp_path / "reports.json"
    assert read_history(path) == []
    first, created = publish(path, START, BAD)
    assert created and first["notification"]["new_exceptions"] == sorted(BAD)
    assert first["source_captured_at"] is None
    assert first["source"]["kind"] == "synthetic"
    assert first["source"]["reference"] == "reports.py daily fixture"
    assert first["dashboard_path"] == "/app/operations-test/"
    assert first["generated_at"] == START.isoformat()
    assert first["checks"]["p95_latency_ms"]["unit"] == "ms"
    assert first["checks"]["error_rate_pct"]["unit"] == "%"
    assert first["checks"]["p95_latency_ms"]["definition"]
    assert publish(path, START + timedelta(hours=1), GOOD) == (first, False)
    second, _ = publish(path, START + timedelta(days=1), BAD)
    assert second["notification"] is None
    recovered, _ = publish(path, START + timedelta(days=2), GOOD)
    assert recovered["exceptions"] == [] and recovered["notification"] is None
    missing, _ = publish(path, START + timedelta(days=3), {})
    assert missing["checks"]["p95_latency_ms"]["status"] == "unavailable"
    assert missing["checks"]["p95_latency_ms"]["value"] is None
    assert missing["notification"]["new_exceptions"] == sorted(BAD)
    for i in range(4, 35):
        publish(path, START + timedelta(days=i), GOOD)
    assert len(read_history(path)) == 30


def test_mcp_protocol_and_rest_share_published_data(tmp_path, monkeypatch):
    monkeypatch.setenv("SHINYHUB_APP_DATA", str(tmp_path))
    with TestClient(create_app(), base_url="http://127.0.0.1:8000",
                    root_path="/app/operations") as client:
        assert client.get("/").json() == {"status": "unavailable", "report": None}
        headers = {"Accept": "application/json, text/event-stream"}

        def rpc(method, params=None):
            response = client.post("/mcp", headers=headers, json={
                "jsonrpc": "2.0", "id": 1, "method": method,
                "params": params or {},
            })
            assert response.status_code == 200, response.text
            result = response.json()["result"]
            assert not result.get("isError"), result
            return result

        init = rpc("initialize", {"protocolVersion": "2025-06-18",
                                  "capabilities": {}, "clientInfo": {"name": "test", "version": "1"}})
        assert init["serverInfo"]["name"] == "Operations reports"
        tools = rpc("tools/list")["tools"]
        assert {tool["name"] for tool in tools} == {"latest_report", "report_history"}
        assert all(tool["annotations"]["readOnlyHint"] for tool in tools)
        assert rpc("tools/call", {"name": "latest_report"})["structuredContent"]["status"] == "unavailable"
        report, _ = publish(report_path(), START, BAD)
        before = report_path().read_bytes()
        result = rpc("tools/call", {"name": "latest_report"})["structuredContent"]
        assert result == client.get("/").json() == {"status": "available", "report": report}
        assert rpc("tools/call", {"name": "report_history"})["structuredContent"] == {"reports": [report]}
        assert report_path().read_bytes() == before


def test_official_mcp_client(tmp_path, monkeypatch):
    import anyio
    import httpx
    from mcp import ClientSession
    from mcp.client.streamable_http import streamable_http_client

    monkeypatch.setenv("SHINYHUB_APP_DATA", str(tmp_path))
    report, _ = publish(report_path(), START, GOOD)
    app = create_app()

    async def connect():
        async with app.router.lifespan_context(app):
            transport = httpx.ASGITransport(app=app)
            async with httpx.AsyncClient(transport=transport) as http:
                async with streamable_http_client(
                    "http://127.0.0.1:8000/mcp", http_client=http
                ) as (read, write, _):
                    async with ClientSession(read, write) as session:
                        await session.initialize()
                        tools = await session.list_tools()
                        assert {t.name for t in tools.tools} == {"latest_report", "report_history"}
                        result = await session.call_tool("latest_report", {})
                        assert not result.isError
                        assert result.structuredContent == {"status": "available", "report": report}

    anyio.run(connect)
