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

Keep the example private and use a client with an authorized ShinyHub login
session, including its session cookie on MCP requests. The normal app
proxy decides access before forwarding a request. Deployment API keys are not
hosted app credentials. Clients that cannot carry an authorized session cannot
connect to a private app this way; do not make an app public merely to connect
a client. This pilot is not an OAuth discovery or platform-wide MCP server.

For real data, replace the synthetic producer with an authorized data source,
record its actual capture time, define the refresh and staleness policy, and
review which data is appropriate for app viewers before publishing reports.

See [scheduled jobs](schedules.md), [persistent data](data.md) and
[publishing APIs](apis.md) for the underlying runtime features.
