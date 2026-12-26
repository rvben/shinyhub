CREATE TABLE IF NOT EXISTS worker_app_removals (
    node_id TEXT NOT NULL REFERENCES workers(node_id) ON DELETE CASCADE,
    app_id INTEGER NOT NULL,
    slug TEXT NOT NULL,
    PRIMARY KEY (node_id, app_id)
);
