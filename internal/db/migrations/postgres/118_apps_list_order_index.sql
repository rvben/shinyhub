-- See sqlite/118_apps_list_order_index.sql: serves the app lists'
-- `ORDER BY created_at DESC, id DESC` without sorting ties.
DROP INDEX IF EXISTS idx_apps_created_at;
CREATE INDEX IF NOT EXISTS idx_apps_created_at ON apps (created_at DESC, id DESC);
