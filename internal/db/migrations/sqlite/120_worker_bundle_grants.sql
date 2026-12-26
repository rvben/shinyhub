CREATE TABLE IF NOT EXISTS worker_bundle_grants (
    node_id TEXT NOT NULL,
    content_digest TEXT NOT NULL,
    expires_at DATETIME NOT NULL,
    PRIMARY KEY (node_id, content_digest)
);
