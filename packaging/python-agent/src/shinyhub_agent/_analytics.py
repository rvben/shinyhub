"""Published analytical tools independent of a browser session."""
from __future__ import annotations

from contextlib import asynccontextmanager
from typing import Any, Callable


class Analytics:
    """Explicitly register app-wide, read-only analytical functions.

    Functions must use data available to every authorized app viewer. They
    cannot rely on a Shiny session, and must enforce any additional data policy.
    """

    def __init__(self, name: str = "Shiny analytics") -> None:
        try:
            from mcp.server.fastmcp import FastMCP
        except ImportError as exc:
            raise ImportError("Install shinyhub-agent[mcp] to use Analytics") from exc
        self._server = FastMCP(name, stateless_http=True, json_response=True,
                               max_request_body_size=16384)
        self._names: set[str] = set()
        self._attached = False

    def tool(self, function: Callable[..., Any]) -> Callable[..., Any]:
        """Publish an explicitly selected analytical function unchanged."""
        from mcp.types import ToolAnnotations
        from ._core import NAME

        if self._attached:
            raise RuntimeError("Register analytical tools before attaching the app")
        if not NAME.fullmatch(function.__name__) or function.__name__ in self._names:
            raise ValueError("Analytical tools need unique lower-case names")
        if not function.__doc__ or not function.__doc__.strip():
            raise ValueError("Analytical tools need a description")
        self._server.tool(annotations=ToolAnnotations(
            readOnlyHint=True, destructiveHint=False, idempotentHint=True,
            openWorldHint=False), structured_output=True)(function)
        self._names.add(function.__name__)
        return function

    def attach(self, app: Any) -> Any:
        """Attach /mcp to a Shiny App while preserving its lifecycle."""
        from starlette.routing import Route

        if self._attached:
            raise RuntimeError("Analytics can only be attached once")
        router = app.starlette_app.router
        if any(getattr(route, "path", None) == "/mcp" for route in router.routes):
            raise ValueError("The app already has an MCP route")
        endpoint = self._server.streamable_http_app()
        original_lifespan = router.lifespan_context

        @asynccontextmanager
        async def lifespan(starlette_app):
            async with original_lifespan(starlette_app) as state:
                async with self._server.session_manager.run():
                    yield state

        router.lifespan_context = lifespan
        router.routes.insert(0, Route("/mcp", endpoint, methods=["GET", "POST", "DELETE"]))
        self._attached = True
        return app
