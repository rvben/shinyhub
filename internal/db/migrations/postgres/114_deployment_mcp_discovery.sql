-- What a deployment's own /mcp route answered when the server asked it for
-- its tools, kept so listing published tools never has to wake the app.
-- Written only when server.mcp_auto_publish is on, once per deployment, and
-- only for a definite answer:
--   discovered  the route listed its tools. tools_json holds the read-only
--               ones as [{"name": ..., "description": ...}]; an empty array
--               means the route answered and offered nothing publishable.
--   absent      the app has no MCP route.
-- No row means the deployment has not been asked yet, or has not given a
-- definite answer, so nothing is published for it. A rollback serves a
-- different deployment row and therefore that deployment's own answer.
CREATE TABLE IF NOT EXISTS deployment_mcp_discovery (
    deployment_id BIGINT PRIMARY KEY REFERENCES deployments(id) ON DELETE CASCADE,
    status TEXT NOT NULL CHECK (status IN ('discovered', 'absent')),
    tools_json TEXT NOT NULL DEFAULT '[]',
    discovered_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
