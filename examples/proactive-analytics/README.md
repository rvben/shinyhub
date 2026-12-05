# Proactive operations reports

A self-contained FastAPI app with a daily synthetic report producer and a
read-only MCP Streamable HTTP endpoint. See the
[proactive analytics guide](../../docs/proactive-analytics.md) for local use,
private deployment, authentication and tool details.

From the repository root, run `make test-proactive-analytics` to verify
publication, notification deduplication and the MCP protocol.
