-- The app lists run `ORDER BY created_at DESC, id DESC`, so apps created in the
-- same second keep one order from page to page. An index that ends at created_at
-- leaves the planner sorting each tie in a temp B-tree; carrying id as well lets
-- it walk the apps in exactly the order the lists ask for.
DROP INDEX IF EXISTS idx_apps_created_at;
CREATE INDEX IF NOT EXISTS idx_apps_created_at ON apps (created_at DESC, id DESC);
