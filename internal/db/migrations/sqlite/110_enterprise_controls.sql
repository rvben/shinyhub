CREATE TABLE IF NOT EXISTS audit_retention (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    through_id BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS trusted_publisher_apps (
    slug TEXT PRIMARY KEY
);
ALTER TABLE deployments ADD COLUMN publisher_name TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN publisher_fingerprint TEXT NOT NULL DEFAULT '';
