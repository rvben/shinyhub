---
description: "Connect an AI client to a ShinyHub instance over MCP, publish read-only functions from an app, and control the endpoint as an operator."
---

# MCP endpoint

A ShinyHub instance serves one Model Context Protocol (MCP) endpoint, at
`/api/mcp`. An AI client connects to that one URL, signs in as a ShinyHub
user, and can then discover the apps that user may open and call the
read-only functions those apps publish.

MCP is a feature of the instance, not of each app. An app does not get its own
client connection. It publishes functions into the instance endpoint by
listing them in its manifest.

| Who | What they do | Where |
| --- | --- | --- |
| Operator | Leaves the endpoint on or turns it off, and sets `server.base_url` so clients can sign in | [Server configuration](#turn-the-endpoint-off) |
| App author | Lists the read-only functions the app publishes | [`shinyhub.toml`](#publish-functions-from-an-app) |
| User | Adds one URL to an AI client and signs in | [The client](#connect-a-client) |

## How it fits together

```text
AI client --> /api/mcp (ShinyHub) --> /app/<slug>/mcp (the app)
              signs the user in       runs the published function
              checks app access
              lists published functions
```

- **ShinyHub answers discovery itself.** It reads the manifest of each app's
  serving deployment, so listing functions does not wake a hibernated app. A
  pending deployment does not change the list.
- **The app runs the function.** When a client calls a published function,
  ShinyHub forwards the call to the app's own `/mcp` route through its normal
  access checks and proxy, with the caller's app identity. The caller's
  platform token and cookies stay on the control plane.
- **Everything is read-only.** The instance tools change nothing, and an app
  publishes only functions its author has listed by name.

An app's manifest names its published functions in `mcp_tools`. The instance
tools `list_app_tools`, `describe_app_tool` and `call_app_tool` list, describe
and call exactly those functions. An operator can instead have the server
[publish what each app registered](#publish-without-a-manifest-change).

## Connect a client

The endpoint is `https://your-shinyhub.example.com/api/mcp` (Streamable HTTP).
It is stateless and uses the same authenticated identity, live role, app
visibility and credential scope as the REST API.

In an OAuth-capable AI client that supports public dynamic client registration,
enter the instance's `/api/mcp` URL and choose **Connect**. ShinyHub opens in
your browser. Sign in if prompted, check the requesting client and return
address, then choose **Allow access**. The browser returns to the client
automatically. Choosing **Deny** returns to the client without granting access.

Any client that meets those requirements works. These are the steps for two
command-line clients.

**Claude Code.** Registering the server and signing in are two separate steps.
The first command only saves the URL and succeeds without signing in:

```bash
claude mcp add --transport http shinyhub https://your-shinyhub.example.com/api/mcp
```

Then start a new Claude Code session, run `/mcp`, select `shinyhub` and choose
**Authenticate**. That opens the consent page. Until you do, the server is
listed as needing authentication and offers no tools.

**Codex.** One command saves the server, detects OAuth and starts the sign-in:

```bash
codex mcp add shinyhub --url https://your-shinyhub.example.com/api/mcp
```

If the sign-in is interrupted, `codex mcp list` shows the server as
`Not logged in`. Run `codex mcp login shinyhub` to start it again.

### Sign-in and tokens

ShinyHub advertises OAuth when `server.base_url` is a bare HTTPS origin (HTTP
loopback also works for development). Without it, clients cannot use the
browser sign-in and must send a token header instead.

After a PKCE code exchange, the client's token expires after one hour or when
the authorizing session expires, whichever comes first. Session revocation
takes effect on the next request. Reconnect for fresh consent when the token
expires.

For clients that accept custom HTTP headers, create a personal token from a
dedicated least-privilege viewer account and configure
`Authorization: Token YOUR_TOKEN`. A valid login JWT can also be sent as
`Authorization: Bearer YOUR_JWT`. Tokens retain their existing platform
permissions outside MCP, so do not hand a privileged deployment credential to
an MCP client. Revocation is checked on every request. Browser sessions use
the normal CSRF requirements.

## Tools

| Tool | Arguments | Result |
| --- | --- | --- |
| `list_apps` | optional `limit` (1 to 100), `offset` | Visible apps, names, descriptions, links and pagination |
| `list_app_tools` | optional `limit` (1 to 100), `offset` | Apps with published functions, filtered to explicit access; follow `next_offset` even when the current page has no functions |
| `describe_app_tool` | `slug`, `tool` | The published function's input schema |
| `call_app_tool` | `slug`, `tool`, optional `arguments` object | The published function's structured result, including any source metadata it supplies |
| `get_report_snapshot` | `slug` | The app's designated structured report export |
| `schedule_status` | `slug` | Schedule names, enabled flags and the last run and success timestamps |
| `app_mcp_endpoint` | `slug` | The app's own MCP URL for the serving bundle with `status` `declared` (from its manifest) or `discovered` (from [automatic publication](#publish-without-a-manifest-change)), or an explicit `unavailable` or `not_declared` result |

### Who can see what

- `list_apps` and `app_mcp_endpoint` follow app visibility: the caller sees
  the apps they could open in the dashboard.
- Published functions and schedule details need explicit access: app
  ownership, membership (directly or through a group), an operator or admin
  role, or a service identity scoped to the app. Public or shared visibility
  alone is not enough, matching the schedules REST API.
- A missing app and a denied app give the same answer, so the endpoint does
  not confirm that a slug exists.

A successful scheduled job is not proof that its underlying source data is
fresh.

### Call a published function

After finding an app with `list_app_tools`, call `call_app_tool` on the same
connection:

```json
{"slug":"operations-reports","tool":"latest_report","arguments":{}}
```

For functions with parameters, pass the slug and function name to
`describe_app_tool` first. Both operations route to the app deployment that
published the name.

ShinyHub allows 30 seconds per call and up to 1 MiB for the app's complete
JSON response. A cold or busy app can temporarily return an unavailable error.

### Report snapshots

For a question about a known dashboard, pass the slug from its `/app/<slug>/`
link to `get_report_snapshot`. One request returns the app's designated report
export. `list_app_tools` advertises `has_report_snapshot: true` for apps that
offer one.

If the snapshot result has `isError: true` and its `structuredContent` is
`{"status":"unavailable","retryable":false}`, stop this lookup and tell the
user the report is unavailable. The same result covers a missing app, denied
access, and a serving bundle without a snapshot designation. An upstream
failure has its own error. Check `isError` first because a successful export
can contain app-defined fields named `status` or `retryable`.

A dashboard-aware Python client can fetch the export before it asks the model.
Pass its already authenticated MCP `ClientSession` and the selected app's slug.
The helper makes exactly one tool call. In the answer step, give the model the
same JSON you would attach from an export and omit the tool menu.

```python
import json
from shinyhub_agent import read_report_snapshot

report = await read_report_snapshot(session, slug="operations-reports")
if report is None:
    print("Report unavailable.")
else:
    # Supply this JSON to the existing export-based answer flow.
    evidence = json.dumps(report, ensure_ascii=False, allow_nan=False)
```

## Publish functions from an app

Declare the functions in the `[app]` section of the bundle's `shinyhub.toml`:

```toml
[app]
framework = "fastapi"
mcp = true
mcp_tools = ["latest_report", "report_history", "compare_report_dates"]
mcp_snapshot_tool = "report_history"

[app.mcp_tool_descriptions]
latest_report = "Latest report or an explicit unavailable status"
```

| Key | Meaning |
| --- | --- |
| `mcp` | The app serves a Streamable HTTP MCP route at `/mcp`. Required by the keys below. |
| `mcp_tools` | Up to 32 function names published through the instance endpoint. Lowercase letters, digits and underscores, starting with a letter. |
| `mcp_tool_descriptions` | Optional description per published name. |
| `mcp_snapshot_tool` | Optional. One of the `mcp_tools` names, returned by `get_report_snapshot`. The function must accept an empty arguments object and return structured JSON. |

`mcp = true` without `mcp_tools` publishes nothing through the instance
endpoint. It only lets `app_mcp_endpoint` report the app's own MCP URL. (With
[`server.mcp_auto_publish`](#publish-without-a-manifest-change) on, such an
app publishes the read-only functions it registered.)

The declaration does not start a server, change app visibility, or grant
credentials to the app. The app itself must serve `/mcp`, and that route must:

- accept stateless MCP POST requests and answer with JSON,
- return an object in `structuredContent`,
- be read-only, enforce any row-level permissions itself, and report where
  its data came from. ShinyHub checks who may call a function, not what the
  function does.

The Python and R helper packages below serve a conforming route and produce
the manifest values for you.

### Publish without a manifest change

Listing every function in every app's manifest means one change per app. An
operator can instead let ShinyHub publish what each app already registered:

```yaml
server:
  mcp_auto_publish: true   # SHINYHUB_SERVER_MCP_AUTO_PUBLISH
```

Off by default. With it on, ShinyHub asks each running app once per
deployment which tools its `/mcp` route offers, stores the answer, and
publishes the ones the app marks read-only (`readOnlyHint`, which the Python
and R helpers below set on every function they register). An app that serves
the route needs no manifest key at all.

- **The manifest still decides when it speaks.** An app that writes
  `mcp_tools` publishes exactly that list, and an empty list publishes
  nothing. An app that writes `mcp = false` publishes nothing. Automatic
  publication applies only to apps that say neither.
- **Only read-only tools.** A tool without `readOnlyHint: true` is never
  published this way, and neither is one whose name a manifest would reject.
  At most 32 are published per app, in name order. `readOnlyHint` is the
  app's own claim: ShinyHub does not inspect what a function does. An app
  with nothing to publish stays `not_declared`.
- **The app is asked by nobody in particular.** The question carries no
  identity headers, even on an app with identity forwarding on, so what is
  published is the catalog the app shows an anonymous caller. An app that
  lists tools only for an identified user publishes them through its
  manifest instead.
- **A sleeping app is never woken to be asked.** ShinyHub asks an app only
  while it is already running, so a hibernated app is listed after its next
  visit, and listing tools never wakes anything. Apps that were deployed
  before the setting was turned on are picked up the same way, with no
  redeploy. An app with `worker_isolation` set to `grouped` or `per_session`
  is asked only while one of its workers is running. The question goes to a
  worker that is already up, one without visitors where there is one, and
  takes no place in the pool: it starts no worker, resumes none and uses up
  no spare. The answer is published for the whole deployment, so tool names
  and descriptions must not depend on the session a worker is serving.
- **Each deployment answers for itself.** A new deployment publishes nothing
  until it has been asked, usually within a minute of starting. A rollback
  publishes what the rolled-back deployment registered.
- **No report snapshot.** `get_report_snapshot` needs `mcp_snapshot_tool`,
  which only a manifest can name.

Who may call a function is unchanged: the same explicit access to the app as
for a listed function. What changes is who decides to publish. With the
setting on, registering a read-only function in app code publishes it to
every user with explicit access to that app, with no manifest line to review, so turn
it on only where app authors are trusted to make that call.

An app whose route gives no definite answer (it errors or times out) is asked
a few more times with growing pauses and then left alone until it is
redeployed or the server restarts. The server log names the app. A catalog
that the app serves in pages is read up to 8 pages; the log says when tools
beyond that were left out.

### Python Shiny

Install the optional `shinyhub-agent[mcp]` extra. Register only app-wide,
read-only functions, before attaching the app. They do not receive a browser
session, so any narrower data permissions must be enforced by the function
itself.

```python
from shiny import App, ui
from shinyhub_agent import Analytics, analytical_result

analytics = Analytics()

@analytics.tool
def current_latency() -> dict[str, object]:
    """Illustrative current latency with its unit."""
    return analytical_result(
        148, unit="ms", definition="95th percentile request latency",
        source="Illustrative fixture", source_captured_at=None, synthetic=True,
    )

app = analytics.attach(App(ui.page_fluid("Dashboard"), lambda input: None))
```

The result helper includes a generation timestamp and dashboard path. Supply
the actual source capture time as a timezone-aware datetime, or `None` when
unknown. Missing values and capture timestamps remain null.

The decorator preserves the original function for direct use in Shiny. Copy
the `analytics.manifest_settings()` values to the manifest's `[app]` section.
For this function, the list is `mcp_tools = ["current_latency"]`.

### R Shiny

Install the local `packaging/r-agent` package from the ShinyHub source tree.
The registry accepts explicitly named functions and named scalar arguments.

```r
library(shiny)
library(shinyhubagent)

registry <- analytics()
registry$tool(
  function(period) c(list(period = period), analytical_result(
    148, "ms", "95th percentile latency", "Illustrative fixture",
    source_captured_at = NULL, synthetic = TRUE
  )),
  name = "current_latency",
  description = "Illustrative latency for a period",
  arguments = list(period = "string")
)
app <- registry$attach(shinyApp(fluidPage("Dashboard"), function(input, output) {}))
```

Copy `registry$manifest_settings()` to the manifest's `[app]` section. The
registry does not evaluate code supplied by clients or expose functions that
were not explicitly registered. It accepts only machine-client requests (no
browser `Origin` header).

### A worked example

[Proactive analytics with MCP](proactive-analytics.md) walks through a
complete app: a scheduled job that publishes daily reports, a FastAPI app that
serves them, and three published functions. It also holds the benchmark and
model-evaluation results for this endpoint.

## Connect directly to an app

An app that declares `mcp = true` also answers MCP clients at
`https://your-shinyhub.example.com/app/<slug>/mcp`. `app_mcp_endpoint` returns
that URL.

Prefer the instance endpoint. A direct connection reaches one app only and
needs an authorized ShinyHub browser session, which most MCP clients cannot
supply.

## Turn the endpoint off

```yaml
server:
  mcp: false   # SHINYHUB_SERVER_MCP
```

On by default. Set it to `false` and the instance serves no MCP endpoint. Off
is absent, not idle: `/api/mcp`, its OAuth sign-in routes under
`/api/mcp/oauth/` and both OAuth discovery documents under `/.well-known/`
answer 404, and tokens issued to MCP clients stop working.

Turning it off does not change apps. A manifest that declares `mcp = true`
still deploys, and the app keeps serving its own `/mcp` route to visitors who
can open the app. To remove that as well, redeploy the app without the route.
