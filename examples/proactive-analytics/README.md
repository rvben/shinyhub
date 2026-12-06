# Proactive operations reports

A self-contained FastAPI app with a daily synthetic report producer and a
read-only MCP Streamable HTTP endpoint. See the
[proactive analytics guide](../../docs/proactive-analytics.md) for local use,
private deployment, authentication and tool details.

The example publishes `report_history` as its instance snapshot. Authorized
clients can call `get_report_snapshot` with the app slug to receive the same
dated observations as the `/reports` export. The source capture time is
unknown for these synthetic measurements. Each report includes its separate
publication time.

For a comparison, call the registered `compare_report_dates` function with
`metric`, `start_date` and `end_date` (UTC dates in YYYY-MM-DD format). For
example, `p95_latency_ms` returns the end value minus the start value in
milliseconds. Changes in `error_rate_pct` use percentage points. The result
includes both observations and reports an unavailable difference if either
value is missing from the retained history.

From the repository root, run `make test-proactive-analytics` to verify
publication, notification deduplication and the MCP protocol.
