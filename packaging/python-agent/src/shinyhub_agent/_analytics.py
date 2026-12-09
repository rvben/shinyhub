"""Published analytical tools independent of a browser session."""
from __future__ import annotations

from contextlib import asynccontextmanager
from datetime import datetime, timezone
import functools
import inspect
from inspect import getdoc
import os
import typing
from typing import TYPE_CHECKING, Any, Callable

if TYPE_CHECKING:
    from mcp import ClientSession


async def read_report_snapshot(session: ClientSession, slug: str) -> dict[str, Any] | None:
    """Fetch once through an authenticated instance MCP session.

    Return None for a terminal unavailable report. Other failures raise so
    callers can distinguish a failed request from an unavailable dashboard.
    """
    result = await session.call_tool("get_report_snapshot", {"slug": slug})
    payload = result.structuredContent
    if result.isError:
        if (isinstance(payload, dict)
                and payload.get("status") == "unavailable"
                and payload.get("retryable") is False):
            return None
        raise RuntimeError("ShinyHub could not retrieve the report snapshot")
    if not isinstance(payload, dict):
        raise ValueError("ShinyHub returned a snapshot without a structured object")
    return payload


def analytical_result(
    value: Any, *, unit: str, definition: str, source: str,
    source_captured_at: datetime | None, synthetic: bool = False,
) -> dict[str, Any]:
    """Describe a metric without confusing response time with source freshness."""
    if not all(isinstance(item, str) and item.strip() for item in (unit, definition, source)):
        raise ValueError("Unit, definition and source must be nonempty")
    if source_captured_at is not None:
        if source_captured_at.utcoffset() is None:
            raise ValueError("Source capture time must include a timezone")
        captured = source_captured_at.astimezone(timezone.utc).isoformat()
    else:
        captured = None
    slug = os.environ.get("SHINYHUB_APP_SLUG")
    return {
        "value": value,
        "unit": unit,
        "definition": definition,
        "source": source,
        "source_captured_at": captured,
        "generated_at": datetime.now(timezone.utc).isoformat(),
        "dashboard_path": f"/app/{slug}/" if slug else None,
        "synthetic": synthetic,
    }


# Return annotations people write for a JSON object or array, which the MCP SDK
# cannot turn into a schema on their own, and the parameterized form it can.
_PLAIN_RESULTS = {dict: dict[str, Any], typing.Dict: dict[str, Any],
                  list: list[Any], typing.List: list[Any]}


def _publishable(function: Callable[..., Any]) -> Callable[..., Any]:
    """Return what to register: the function itself, or a forwarding wrapper
    that states a plain dict or list result in a form the SDK can describe.
    The app's own function is never modified."""
    signature = inspect.signature(function, eval_str=True)
    result = _PLAIN_RESULTS.get(signature.return_annotation)
    if result is None:
        return function
    if inspect.iscoroutinefunction(function):
        @functools.wraps(function)
        async def forward(*args: Any, **kwargs: Any) -> Any:
            return await function(*args, **kwargs)
    else:
        @functools.wraps(function)
        def forward(*args: Any, **kwargs: Any) -> Any:
            return function(*args, **kwargs)
    forward.__signature__ = signature.replace(return_annotation=result)  # type: ignore[attr-defined]
    return forward


class _DelegatedRequestHost:
    """Give platform-delegated MCP requests a stable SDK-local authority."""

    def __init__(self, app):
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope["type"] == "http" and scope["method"] == "POST":
            headers = dict(scope["headers"])
            # ShinyHub strips external X-Shinyhub-* headers before forwarding.
            # Only the internal call uses this authority. Preserve the SDK's
            # DNS rebinding protection on requests from browsers.
            if headers.get(b"x-shinyhub-analytics-call") == b"1" and b"origin" not in headers:
                scope = {**scope, "headers": [
                    (k, b"localhost:80" if k == b"host" else v) for k, v in scope["headers"]
                ]}
        await self.app(scope, receive, send)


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
        self._descriptions: dict[str, str] = {}
        self._attached = False

    def tool(self, function: Callable[..., Any]) -> Callable[..., Any]:
        """Publish an explicitly selected analytical function unchanged."""
        from mcp.types import ToolAnnotations
        from ._core import NAME

        if self._attached:
            raise RuntimeError("Register analytical tools before attaching the app")
        if not NAME.fullmatch(function.__name__) or function.__name__ in self._names:
            raise ValueError("Analytical tools need unique lower-case names")
        description = getdoc(function)
        if not description or len(description.encode("utf-8")) > 2000:
            raise ValueError("Analytical tools need a description")
        from mcp.server.fastmcp.exceptions import InvalidSignature

        try:
            self._server.tool(annotations=ToolAnnotations(
                readOnlyHint=True, destructiveHint=False, idempotentHint=True,
                openWorldHint=False), structured_output=True)(_publishable(function))
        except InvalidSignature as exc:
            raise ValueError(
                f"Analytical tool {function.__name__} needs a return annotation that "
                "describes its result, such as -> dict[str, Any] for an object "
                f"(the result of analytical_result): {exc}") from exc
        self._names.add(function.__name__)
        self._descriptions[function.__name__] = description
        return function

    def manifest_settings(self) -> dict[str, Any]:
        """Return the app manifest settings for the explicitly registered tools."""
        return {"mcp": True, "mcp_tools": sorted(self._names),
                "mcp_tool_descriptions": dict(sorted(self._descriptions.items()))}

    def attach(self, app: Any) -> Any:
        """Attach /mcp to a Shiny App while preserving its lifecycle."""
        from starlette.routing import Route

        if self._attached:
            raise RuntimeError("Analytics can only be attached once")
        router = app.starlette_app.router
        if any(getattr(route, "path", None) == "/mcp" for route in router.routes):
            raise ValueError("The app already has an MCP route")
        endpoint = self._server.streamable_http_app()
        endpoint.add_middleware(_DelegatedRequestHost)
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
