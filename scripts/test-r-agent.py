"""Exercise the R Shiny analytical registry with an official MCP client."""
import os
from datetime import datetime
from pathlib import Path
import socket
import subprocess
import tempfile
import time

import anyio
import httpx
from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client

ROOT = Path(__file__).resolve().parents[1]


async def exercise(url):
    async with streamable_http_client(url + "/mcp") as (read, write, _):
        async with ClientSession(read, write) as session:
            await session.initialize()
            tools = await session.list_tools()
            assert [t.name for t in tools.tools] == ["latency"]
            assert tools.tools[0].annotations.readOnlyHint
            result = await session.call_tool("latency", {"period": "week"})
            assert not result.isError, result
            content = result.structuredContent.copy()
            generated = datetime.fromisoformat(content.pop("generated_at"))
            assert generated.tzinfo is not None
            assert content == {
                "period": "week", "value": 148, "unit": "ms", "synthetic": True,
                "definition": "Illustrative latency", "source": "Fixture",
                "source_captured_at": None, "dashboard_path": "/app/fixture/",
            }
            assert (await session.call_tool("latency", {"period": 42})).isError
            assert (await session.call_tool("not_registered", {})).isError


def main():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    url = f"http://127.0.0.1:{port}"
    with tempfile.TemporaryDirectory() as library, tempfile.TemporaryFile(mode="w+") as log:
        subprocess.run(["R", "CMD", "INSTALL", "--library=" + library,
                        str(ROOT / "packaging/r-agent")], check=True, stdout=log, stderr=log)
        proc = subprocess.Popen(
            ["Rscript", "scripts/fixtures/r-agent.R"], cwd=ROOT,
            env={**os.environ, "PORT": str(port), "R_LIBS": library, "SHINYHUB_APP_SLUG": "fixture"}, stdout=log, stderr=log)
        try:
            deadline = time.monotonic() + 20
            with httpx.Client(trust_env=False, timeout=2) as client:
                while True:
                    try:
                        res = client.get(url + "/")
                        assert res.status_code == 200 and "Operations dashboard" in res.text
                        break
                    except httpx.TransportError:
                        if time.monotonic() > deadline or proc.poll() is not None:
                            raise
                        time.sleep(0.1)
            anyio.run(exercise, url)
            print("R Shiny dashboard and read-only MCP tool verified")
        except BaseException:
            log.seek(0)
            print(log.read()[-4000:])
            raise
        finally:
            proc.terminate()
            proc.wait(timeout=10)


if __name__ == "__main__":
    main()
