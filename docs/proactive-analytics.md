---
description: "Publish scheduled analytical reports and expose them through a read-only MCP endpoint under normal ShinyHub app access controls."
---

# Proactive analytics with MCP

The [proactive analytics example](https://github.com/rvben/shinyhub/tree/main/examples/proactive-analytics)
combines scheduled jobs, persistent reports, FastAPI and the Model Context
Protocol (MCP). It needs no model, model credentials or external data service.

## Try it locally

From the repository root:

```bash
shinyhub schedule run --local daily-report examples/proactive-analytics
shinyhub dev examples/proactive-analytics
```

The application serves its latest report at the app root and up to 30 daily
reports at `/reports`. It generates synthetic examples, not actual monitoring
observations. Reports distinguish generation time from source capture time
(which is unavailable for the synthetic input).

The daily job checks latency and error rate against explicit targets. Missing
metrics are unavailable rather than zero. An exception that was not present in
the previous report creates an inbox notification in the published report.
Continued exceptions do not create repeated notifications. No email, webhook
or external notification is sent.

The producer publishes the entire bounded history with an atomic file rename
in the app's persistent data directory. A repeated run for the same UTC day
does not publish again. The application reads the file on each request, so a
successful refresh does not require a serving process restart.

## Deploy privately

```bash
shinyhub deploy examples/proactive-analytics --slug operations-reports --visibility private
shinyhub schedule run operations-reports daily-report
```

The manifest schedules a daily refresh at 06:00 in the server's configured
timezone. The report date is UTC. This uses a normal deployment, not a draft:
draft bundles cannot declare schedules.

## Connect an MCP client

The Streamable HTTP endpoint is
`https://your-shinyhub.example.com/app/operations-reports/mcp`.
It supports two read-only tools:

| Tool | Result |
| --- | --- |
| `latest_report` | Latest report or explicit unavailable status |
| `report_history` | Bounded history, including new exception notifications |

The reports and the HTTP API read exactly the same published data. There are no
tools to edit reports, launch schedules, execute code, or read arbitrary files.
The MCP server does not store client sessions.

Keep the example private. Use the instance endpoint below to discover and call
both tools with one connection. Clients connecting directly to the hosted
app endpoint need an authorized ShinyHub browser session.

For real data, replace the synthetic producer with an authorized data source,
record its actual capture time, define the refresh and staleness policy, and
review which data is appropriate for app viewers before publishing reports.

See [scheduled jobs](schedules.md), [persistent data](data.md) and
[publishing APIs](apis.md) for the underlying runtime features.

## Instance MCP endpoint

The native discovery features and the example manifest require a ShinyHub
build that supports native MCP.

The platform endpoint is `https://your-shinyhub.example.com/api/mcp` (Streamable
HTTP). It is stateless and uses the same authenticated identity, live role,
app visibility and credential scope as the REST API. Its tools are:

| Tool | Arguments | Result |
| --- | --- | --- |
| `list_apps` | optional `limit` (1 to 100), `offset` | Visible apps, names, descriptions, links and pagination |
| `list_analytics` | optional `limit` (1 to 100), `offset` | Apps with explicitly published analytical tools, filtered to explicit access; follow `next_offset` even when the current page has no tools |
| `describe_analytics` | `slug`, `tool` | The published function's input schema |
| `call_analytics` | `slug`, `tool`, optional `arguments` object | The published function's structured result, including any source metadata it supplies |
| `schedule_status` | `slug` | Schedule names, enabled flags and the last run and success timestamps |
| `app_mcp_endpoint` | `slug` | The declared MCP URL for the serving bundle, or an explicit unavailable/not-declared result |

Schedule details require explicit membership, ownership or an appropriate
operator/service identity, just like the schedules REST API. Public visibility
alone is not enough. A successful job is not proof that its underlying source
data is fresh.

For clients that accept custom HTTP headers, create a personal token from a
dedicated least-privilege viewer account and configure
`Authorization: Token YOUR_TOKEN`. A valid login JWT can also be sent as
`Authorization: Bearer YOUR_JWT`. Tokens retain their existing platform
permissions outside MCP; do not hand a privileged deployment credential to
an MCP client. Revocation is checked on every request. Browser sessions use
the normal CSRF requirements. There is no new OAuth authorization server or
automatic OAuth consent flow in this implementation.

App authors can advertise their own MCP endpoint by declaring:

```toml
[app]
framework = "fastapi"
mcp = true
mcp_tools = ["latest_report", "report_history"]
```

The Python registry offers `analytics.manifest_settings()` and the R registry
offers `registry$manifest_settings()` to obtain the corresponding manifest values
from registered functions. Use these values when preparing the deployment manifest.

List up to 32 read-only analytical functions in `mcp_tools`. The optional
`[app.mcp_tool_descriptions]` table maps names to descriptions. ShinyHub reads
the serving bundle for discovery without waking the app. A pending deployment
does not change the catalog.

For example, after finding the `operations-reports` app with `list_analytics`,
call `call_analytics` with the following arguments on the same connection.

```json
{"slug":"operations-reports","tool":"latest_report","arguments":{}}
```

For functions with parameters, pass the slug and tool name to
`describe_analytics` first. Both operations require explicit access and route
to the app deployment that published the name. ShinyHub sends the authenticated
app identity through its normal access middleware and proxy. The caller's
platform token and cookies stay on the control plane.

The app endpoint must support stateless MCP POST requests with JSON responses
and return an object in `structuredContent`. The bridge allows 30 seconds per
request and up to 1 MiB for the app's complete JSON response. A cold or busy
app can temporarily return an unavailable error. The app author is responsible
for read-only behavior, row-level permissions and source provenance.

## Local benchmarks

Run the isolated, end-to-end benchmark against a freshly built ShinyHub binary:

```bash
make benchmark-mcp MCP_REQUESTS=100 MCP_CONCURRENCY=1
make benchmark-mcp MCP_REQUESTS=300 MCP_CONCURRENCY=8
```

The harness starts a separate loopback server and SQLite database, deploys
the private report example, runs the scheduled report, verifies anonymous
requests are denied, checks the registered app endpoint, and measures
successful warm requests with identical report payloads and persistent HTTP
connections. It reports median and p95 request latency and requests/second.
The discovery REST response carries more fields than the MCP projection, so
that comparison measures the actual endpoints rather than pure protocol
overhead. It does not benchmark model quality, cold starts, real data sources,
or production capacity. To benchmark an existing release-style binary without
rebuilding it, run the same script with its `--binary` argument.

### Example benchmark results

A local release-style build (Go 1.26.11, macOS arm64, 12 logical CPUs) served
all 2,250 measured requests successfully. The benchmark exercised the proxy,
the application runtime and SQLite, not mocked handlers.

| Endpoint | Serial median / p95 | 8 concurrent median / p95 | 8 concurrent requests/s |
| --- | ---: | ---: | ---: |
| Report REST | 2.63 / 12.82 ms | 7.61 / 23.03 ms | 815 |
| Report MCP | 3.18 / 6.17 ms | 24.30 / 77.95 ms | 241 |
| Discovery REST | 1.53 / 3.05 ms | 13.94 / 34.51 ms | 493 |
| Discovery MCP | 1.59 / 2.72 ms | 12.40 / 26.29 ms | 563 |
| Schedule MCP | 2.31 / 3.61 ms | 15.86 / 27.42 ms | 485 |

There were 150 requests per serial case and 300 per concurrent case. The
workstation was busy (one-minute load averages of 29.4 and 26.5), and earlier
runs varied substantially, especially for the Python report server. These
results indicate successful operation and millisecond-scale warm latency,
not a throughput guarantee or a precise estimate of MCP overhead.

The stripped Linux amd64 release build increased from 56,098,978 to 57,888,930
bytes (+3.2%) with the native MCP SDK. Release artifact checks pass with the
measured size allowance, package initialization within budget and the existing
AWS linking allowlist unchanged.

### Publish a Python Shiny analytical function

Install the optional `shinyhub-agent[mcp]` extra (from a build containing
`Analytics`). Register only app-wide, read-only functions, before attaching
the app. They do not receive a browser session; any narrower data permissions
must be enforced by the function itself.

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
the actual source capture time as a timezone-aware datetime, or None when
unknown. Missing values and capture timestamps remain null.

The decorator preserves the original function for direct use in Shiny.
The same application serves the MCP endpoint at `/mcp`. Copy the
`analytics.manifest_settings()` values to the manifest's `[app]` section.
For this function, the tool list is `mcp_tools = ["current_latency"]`.

### Publish an R Shiny analytical function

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

Copy `registry$manifest_settings()` to the manifest's `[app]` section to
publish `current_latency` through the instance endpoint. The app also serves
its own MCP endpoint. The registry does not evaluate code supplied by clients
or expose functions that were not explicitly registered. It accepts only
machine-client requests (no browser Origin header).

## Local model evaluation

Run `make eval-mcp-reports` with an installed Ollama model on the local machine
(default: `qwen3.5:9b`). The script publishes two fixed synthetic reports in a
temporary directory, reads actual MCP tool descriptions, asks the model to
select a report tool, calls that tool, and asks the model for a structured
answer grounded in its result. The expected answers are independent constants.
Each case prints its selected tool, answer, correctness and elapsed time.

A local run on December 5, 2026 returned:

| Question | Selected tool | Answer | Result |
| --- | --- | --- | --- |
| Latest p95 latency | latest_report | 164 ms | Correct |
| January 1 p95 latency | report_history | 137 ms | Correct |
| Source capture timestamp | latest_report | null | Correct |
| Error rate unit | latest_report | % | Correct |

Tool selection and answer accuracy were both 4/4. This is an initial synthetic
smoke evaluation, not a general accuracy estimate. The app MCP is exercised
directly in process; authorization through the native hub is covered separately
by `make test-mcp`. The evaluation does not yet combine the model and hub
authorization in one end-to-end test. Model calls are local and require no
cloud API key.


Run `make eval-mcp-catalog MCP_REQUESTS=5` to evaluate model selection against
the catalog returned by an isolated ShinyHub server. It creates a private
synthetic report app and a separate viewer without app membership. Only the
catalog, not credentials or report data, is sent to the local model.

The December 5, 2026 run selected `operations-reports:latest_report` for the
authorized caller and `unavailable` for the restricted caller (2/2). The
restricted catalog had no apps, so this tests handling an empty authorized
catalog, not the model's ability to resist a malicious request. All 30 measured
API requests succeeded; catalog latency was 1.72 ms median and 2.22 ms p95
at concurrency 1. These are smoke measurements, not throughput estimates.

### Paired comparison against report export

The report evaluation also compares three conditions on the same seven
questions: no report, a complete JSON report export, and a report selected
through MCP. Condition order rotates between questions. Expected answers are
independent constants; prompt token counts include tool selection in the MCP
condition.

A local Qwen 3.5 9B run produced:

| Condition | Correct answers | Prompt tokens | Total seconds |
| --- | ---: | ---: | ---: |
| No data | 1/7 | 323 | 10.84 |
| Full export | 7/7 | 3515 | 20.15 |
| MCP | 6/7 | 4049 | 47.01 |

MCP selected the correct tool for six questions. For the two-day latency
difference it selected the latest report instead of history, and returned
null. The export answered all seven questions correctly. This small fixture
does not show an accuracy or efficiency advantage over a complete export;
MCP's potential benefit is selective access to larger or changing datasets.
The evaluation does not yet measure that advantage. Timings are indicative
only and include model requests on the local workstation.
