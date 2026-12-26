CREATE TABLE IF NOT EXISTS worker_join_tokens (
    id TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE,
    tier TEXT NOT NULL,
    name TEXT NOT NULL DEFAULT '',
    created_by INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at DATETIME NOT NULL,
    expires_at DATETIME NOT NULL,
    used_at DATETIME,
    node_id TEXT NOT NULL DEFAULT '',
    key_hash TEXT NOT NULL DEFAULT ''
);
