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

Connect the client to the instance, not to the app. One connection to
`https://your-shinyhub.example.com/api/mcp` discovers this app and calls its
functions as the signed-in user. [MCP endpoint](mcp.md) covers client setup,
sign-in, the instance tools and access rules.

The example's manifest publishes three read-only functions:

```toml
[app]
framework = "fastapi"
mcp = true
mcp_tools = ["latest_report", "report_history", "compare_report_dates"]
mcp_snapshot_tool = "report_history"
```

| Function | Result |
| --- | --- |
| `latest_report` | Latest report or explicit unavailable status |
| `report_history` | Bounded history, including new exception notifications |
| `compare_report_dates` | Two dated metric values, their units and provenance, and the difference between them |

Find the app with the instance tool `list_app_tools`, then call a function
with `call_app_tool`:

```json
{"slug":"operations-reports","tool":"latest_report","arguments":{}}
```

`get_report_snapshot` with `{"slug":"operations-reports"}` returns the same
report object as the example's authorized `/reports` export in one request,
because the manifest designates `report_history` as the snapshot.

For a comparison with known dates and metric, `compare_report_dates` returns
the operands and the signed `difference` (`end.value - start.value`). Display
`difference` with `difference_unit` directly when the status is `available`.
This preserves a computed zero or negative change. A missing observation
produces a null difference.

The reports and the HTTP API read exactly the same published data. There are no
functions to edit reports, launch schedules, execute code, or read arbitrary
files. The app's MCP route does not store client sessions.

Keep the example private. For real data, replace the synthetic producer with
an authorized data source, record its actual capture time, define the refresh
and staleness policy, and review which data is appropriate for app viewers
before publishing reports.

See [scheduled jobs](schedules.md), [persistent data](data.md) and
[publishing APIs](apis.md) for the underlying runtime features, and
[publish functions from an app](mcp.md#publish-functions-from-an-app) to do
the same from a Python or R Shiny app.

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

## Local model evaluation

Run `make eval-mcp-reports` with Ollama and its `qwen3.5:9b` model installed,
or set `MCP_EVAL_MODEL` to another tool-calling model. The target builds the
ShinyHub binary, deploys a private example app on a temporary local server,
and publishes ten fixed daily reports. For each of eight cases it starts a
fresh conversation under each of three conditions in rotating order.

| Condition | Evidence the agent receives |
| --- | --- |
| No data | The question alone |
| Full export | The authorized historical JSON export, or an access-denied message for the restricted viewer |
| Instance MCP | The platform tools advertised to the current identity at `/api/mcp`. The model can discover, inspect and call app functions across up to six turns. |

The expected answers cover a current metric, a historical metric, a two-day
difference, a missing source timestamp, a unit, a definition, a dashboard path
and a private metric requested by an unauthorized viewer. The harness checks
that the report owner can retrieve the expected value and that the viewer is
denied both an export and a direct tool invocation. It records each answer,
tool call, error, elapsed time and Ollama's reported prompt tokens.

### Results on the ten-report fixture

On December 6, 2026 a single Qwen 3.5 9B run on macOS produced these results.
The instance tools were then named `list_analytics`, `describe_analytics` and
`call_analytics`. Rerun the target to measure the current names.

| Condition | Correct answers | Reported prompt tokens across turns | Total seconds |
| --- | ---: | ---: | ---: |
| No data | 2/8 | 649 | 53.25 |
| Full export | 8/8 | 16,256 | 82.35 |
| Instance MCP | 5/8 | 58,572 | 244.16 |

The agent used the instance endpoint to return the current and historical
latencies, error-rate unit, dashboard path and metric definition. It exhausted
six turns on the missing source timestamp, the two-day latency difference and
the unauthorized viewer's question. That viewer's catalog was empty and a
guessed analytical call failed. Access control held, but the model never
returned the requested null answer.

The exact selection score was 4/8. This credits one call to the expected
analytical function, or zero analytical calls for the restricted viewer.
Discovery and schema inspection are allowed. A repeated call or an extra
function loses credit even when the answer is correct. The definition case,
for example, read both the latest report and its history.

On this fixture, the complete authorized export gave the highest accuracy
and the instance MCP provided live per-user discovery and invocation. The
timings include model inference on a shared workstation. Token counts are
Ollama's per-request measurements summed over turns. One run with ten
synthetic reports gives limited evidence about other datasets and clients.

Run `make eval-mcp-catalog MCP_REQUESTS=5` for the separate catalog-only
selection evaluation, or `make benchmark-mcp` to measure the HTTP paths
without model inference.

### Snapshot delivery and report size

`make eval-mcp-snapshots` compares three ways of answering a question about a
known dashboard. Each path gets the same slug, question and model settings.
For an authorized user the harness verifies that the private HTTP export and
the MCP snapshot serialize to identical compact JSON. The attached path puts
that JSON in the user message. The two MCP paths let the model request it as a
tool result. One offers the snapshot immediately. The other offers the catalog
first and, after discovery, offers the snapshot. After either path retrieves
the snapshot, the client asks for the answer with tool use disabled.

In a local run on December 6, 2026, Qwen 3.5 9B answered four fresh questions
against ten synthetic daily reports. Time includes inference and any MCP calls.
The attached export was already available when timing started.

| Delivery | Correct outcomes | Correct model answers | Tool calls | Total seconds |
| --- | ---: | ---: | ---: | ---: |
| Attached export | 3/4 | 3 | 0 | 25.5 |
| Known snapshot | 3/4 | 2 | 4 | 38.6 |
| Catalog then snapshot | 2/4 | 2 | 4 | 38.1 |

The known snapshot and export both yielded the correct dated value (171 ms)
and the correct unknown source timestamp. All three paths gave the same wrong
signed change, -9 ms for an actual -15 ms. The catalog-first agent also
abstained on the dated value before making any calls. The restricted viewer
received no private data. The known snapshot produced a terminal server
response and the client ended the lookup. The other two paths returned a
model-generated null, including one abstention before any lookup.

A dashboard-aware client can instead fetch the snapshot itself. In a separate
paired run, `make eval-mcp-snapshots MCP_SNAPSHOT_PROFILE=prefetch` checked
that the three authorized requests to Ollama were byte-equivalent after
canonical JSON serialization, including the messages, settings and absence of
tools. All three model answers matched their attached-export counterparts,
including the wrong arithmetic. Both clients delivered 3/4 correct outcomes.
The prefetched path performed one live MCP call per question and ended the
denied lookup without sending anything to the model. Repeated identical
requests on a warmed local model make timing in this control a poor predictor
of production latency.

With `MCP_SNAPSHOT_PROFILE=menu`, the full platform menu stays available for
up to six turns. Qwen chose
the snapshot first on all three follow-up cases. It requested the same report
twice for both the signed change and the source timestamp, exceeding the
4,096-token context both times. On the restricted case, the client stopped
after one denied call. That produced one correct user outcome from seven
calls across the three cases.

Thirty daily reports occupied 21,776 bytes. Two further paired questions
required 5,815 to 6,006 input tokens across the three paths. Ollama rejected
all six oversized requests with truncation disabled. A client-selected
`compare_report_dates` call returned the January 3 and January 22 values (119
and 195 ms) and their computed difference (+76 ms), verified against the
export. Its answer prompt fit in 342 tokens, but the model reversed the sign.
A dashboard can display the structured `difference` and `difference_unit`
fields directly when presenting a computed change.

These are single-run results from a shared workstation. The staged catalog
arm measures an extra discovery step for an already-known dashboard. Each
condition was evaluated with the same 4,096-token budget. The preceding
eight-case benchmark used a different question set and an 8,192-token budget.

### Choosing a tool without a dashboard link

In a local paired evaluation, Qwen 3.5 9B answered 20 dashboard-derived
questions using two private reports with frozen observations. Each question
started a fresh conversation. The viewer could discover authorized apps and
use a decimal calculator in both conditions. One condition offered an
authorized JSON download. The other offered the full ShinyHub MCP menu.
The model chose its own dashboard, tool and arguments. Both paths served
identical reports for each authorized viewer.

| Result | JSON download | Instance MCP |
| --- | ---: | ---: |
| Correct answer, unit and date, accepting the exact observation timestamp | 15/20 | 14/20 |
| Correct with the requested date-only format | 5/20 | 3/20 |
| Model calls across 20 questions | 81 | 94 |
| Median elapsed time per question | 16.6 s | 23.1 s |

Both paths returned the right value, unit and observation on all nine ordinary
lookups. JSON answered all five arithmetic questions. MCP answered three.
On the other two, the model found the correct comparison tool, repeatedly
supplied dates where a metric was required, and received a generic tool error.
One conversation ended with an incorrect access denial and one exhausted its
turn budget.

Both paths supplied values for two absent dates and guessed a metric on both
ambiguous questions. The service withheld private report data in all four
restricted conversations. MCP explained both denials correctly. The JSON
workflow described one restricted report as missing.

Neither workflow met the proposed 18/20 bar for a timed user trial. These
measurements used one model on a shared workstation and excluded manual file
transfers. The two observed monitoring changes were zero. The benchmark does
not establish which workflow saves users time.

The same 20 questions were also run through the native Claude Code and Codex
subscription clients at medium effort. Each conversation could discover its
own tools. Checks on the trial endpoint verified that it served identical
reports to both authorized paths and withheld them from restricted viewers.

| Client | JSON export, exact format | MCP, exact format | Median export / MCP time |
| --- | ---: | ---: | ---: |
| Codex, GPT-6.2 Astra | 20/20 | 20/20 | 14.7 s / 17.0 s |
| Claude Code, Opus 5.5 | 0/20 | 0/20 | 5.7 s / 6.2 s |
| Claude Code, Opus 5.5 with native JSON schema | 20/20 | 20/20 | 5.4 s / 5.9 s |

Every plain Opus reply contained a correct answer object together with
explanatory prose. In a separate 40-trial run, the client requested native
structured output using a schema for the three required fields. All 40
structured results matched the answer key. Both subscription clients handled
missing dates, ambiguous metrics and access denials correctly on both paths.
No restricted trial returned private readings. One plain Opus reply inferred
a collection schedule from the two archived observations. The source only
established the dates of those observations.

The paired results support trying either client on these dashboards. They
establish no accuracy advantage for MCP over the authorized export on this
question set. Timing includes client startup and network activity, with up
to two trials per provider running concurrently, and excludes human file
handling.
