-- Only an upload whose candidate workers are confirmed stopped may opt in.
-- Failed deployment history alone does not establish that its files are safe
-- to remove. A rollback can also share the bundle of a serving deployment.
ALTER TABLE deployments ADD COLUMN upload_cleanup_pending INTEGER NOT NULL DEFAULT 0
    CHECK (upload_cleanup_pending IN (0, 1));
CREATE INDEX idx_deployments_upload_cleanup ON deployments (app_id)
    WHERE upload_cleanup_pending = 1;
